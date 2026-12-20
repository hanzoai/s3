// Copyright (C) 2026, Hanzo AI Inc. All rights reserved.
// See the file LICENSE for licensing terms.

package luxdb

import (
	"sync"

	"lux.network/database"
)

const (
	// maxGroupCommitOps and maxGroupCommitBytes keep each coalesced DB
	// transaction comfortably below the backend's maxBatchCount / maxBatchSize
	// limits while still coalescing full concurrent bursts into a single fsync.
	maxGroupCommitOps   = 256
	maxGroupCommitBytes = 4 << 20 // 4 MiB
)

type gcOp struct {
	key   []byte
	value []byte
	del   bool
}

type gcBatch struct {
	ops  []gcOp
	done chan struct{}
	err  error
}

// groupCommitter coalesces concurrent Put/Delete writes into a single durable
// database.Batch transaction using baton-passing leader election.
//
// Durability is unchanged: every caller blocks until its own write has been
// durably synced to disk (vlog + WAL when syncWrites is enabled). At C=1 the
// caller executes directly with zero channel/goroutine hops; under concurrency
// (C=16/64) all arrivals while a sync is in flight coalesce into the very next
// single-fsync batch.
type groupCommitter struct {
	mu     sync.Mutex
	active bool
	next   *gcBatch
	turn   chan struct{}
}

func (gc *groupCommitter) submit(db database.Database, op gcOp) error {
	gc.mu.Lock()
	if !gc.active {
		gc.active = true
		gc.turn = make(chan struct{})
		gc.mu.Unlock()

		err := execSingleOp(db, op)
		gc.finishActive()
		return err
	}

	b := gc.next
	isLeader := false
	if b == nil {
		b = &gcBatch{
			ops:  make([]gcOp, 0, 16),
			done: make(chan struct{}),
		}
		gc.next = b
		isLeader = true
	}
	b.ops = append(b.ops, op)
	myTurn := gc.turn
	gc.mu.Unlock()

	if !isLeader {
		<-b.done
		return b.err
	}

	// Wait for the currently active writer to finish its fsync and pass the baton.
	<-myTurn

	// Detach our accumulated batch so new arrivals form the following batch.
	gc.mu.Lock()
	gc.next = nil
	gc.turn = make(chan struct{})
	gc.mu.Unlock()

	b.err = execBatchOps(db, b.ops)
	close(b.done)
	gc.finishActive()
	return b.err
}

func (gc *groupCommitter) finishActive() {
	gc.mu.Lock()
	if gc.next == nil {
		gc.active = false
		gc.turn = nil
		gc.mu.Unlock()
		return
	}
	turn := gc.turn
	gc.mu.Unlock()
	close(turn)
}

func execSingleOp(db database.Database, op gcOp) error {
	if op.del {
		return db.Delete(op.key)
	}
	return db.Put(op.key, op.value)
}

func execBatchOps(db database.Database, ops []gcOp) error {
	if len(ops) == 0 {
		return nil
	}
	if len(ops) == 1 {
		return execSingleOp(db, ops[0])
	}

	for start := 0; start < len(ops); {
		batch := db.NewBatch()
		chunkBytes := 0
		count := 0
		for start < len(ops) {
			op := ops[start]
			opBytes := len(op.key) + len(op.value) + 32
			if count > 0 && (count >= maxGroupCommitOps || chunkBytes+opBytes > maxGroupCommitBytes) {
				break
			}
			var err error
			if op.del {
				err = batch.Delete(op.key)
			} else {
				err = batch.Put(op.key, op.value)
			}
			if err != nil {
				return err
			}
			chunkBytes += opBytes
			count++
			start++
		}
		if err := batch.Write(); err != nil {
			return err
		}
	}
	return nil
}
