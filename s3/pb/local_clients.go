// Copyright (C) 2026, Hanzo AI Inc. All rights reserved.
// See the file LICENSE for licensing terms.

package pb

import (
	"net"
	"strconv"
	"sync"
	"sync/atomic"

	"hanzo.ai/s3/s3/pb/filer_pb"
	"hanzo.ai/s3/s3/pb/master_pb"
)

type localFilerEntry struct {
	hosts  map[string]struct{}
	client filer_pb.HanzoFilerClient
}

type localMasterEntry struct {
	hosts  map[string]struct{}
	client master_pb.HanzoClient
}

var (
	localFilerMu      sync.RWMutex
	localFilerClients = make(map[int]*localFilerEntry)
	localFilerCount   atomic.Int32

	localMasterMu      sync.RWMutex
	localMasterClients = make(map[int]*localMasterEntry)
	localMasterCount   atomic.Int32
)

func buildLocalHostSet(hosts ...string) map[string]struct{} {
	set := map[string]struct{}{
		"":          {},
		"localhost": {},
		"127.0.0.1": {},
		"::1":       {},
	}
	for _, h := range hosts {
		if h != "" && h != "0.0.0.0" && h != "::" {
			set[h] = struct{}{}
		}
	}
	return set
}

// RegisterLocalFilerClient registers an in-process HanzoFilerClient for a
// FilerServer running on grpcPort in this process. Non-streaming dials to any
// matching host:grpcPort bypass loopback TCP/ZAP serialization entirely.
func RegisterLocalFilerClient(grpcPort int, client filer_pb.HanzoFilerClient, hosts ...string) {
	if grpcPort <= 0 || client == nil {
		return
	}
	localFilerMu.Lock()
	localFilerClients[grpcPort] = &localFilerEntry{
		hosts:  buildLocalHostSet(hosts...),
		client: client,
	}
	localFilerCount.Store(int32(len(localFilerClients)))
	localFilerMu.Unlock()
}

// UnregisterLocalFilerClient removes the in-process filer client for grpcPort.
func UnregisterLocalFilerClient(grpcPort int) {
	localFilerMu.Lock()
	delete(localFilerClients, grpcPort)
	localFilerCount.Store(int32(len(localFilerClients)))
	localFilerMu.Unlock()
}

func resolveLocalFilerClient(addr ServerAddress) filer_pb.HanzoFilerClient {
	if addr == "" || localFilerCount.Load() == 0 {
		return nil
	}
	grpcAddr := addr.ToGrpcAddress()
	host, portStr, err := net.SplitHostPort(grpcAddr)
	if err != nil {
		return nil
	}
	port, err := strconv.Atoi(portStr)
	if err != nil {
		return nil
	}
	localFilerMu.RLock()
	entry := localFilerClients[port]
	if entry != nil {
		if _, ok := entry.hosts[host]; ok {
			c := entry.client
			localFilerMu.RUnlock()
			return c
		}
	}
	localFilerMu.RUnlock()
	return nil
}

// HasLocalFilerClient reports whether at least one address in addrs resolves
// to an in-process FilerServer registered in this process.
func HasLocalFilerClient(addrs []ServerAddress) bool {
	if localFilerCount.Load() == 0 {
		return false
	}
	for _, a := range addrs {
		if resolveLocalFilerClient(a) != nil {
			return true
		}
	}
	return false
}

// RegisterLocalMasterClient registers an in-process master HanzoClient for a
// MasterServer running on grpcPort in this process. Non-streaming dials to any
// matching host:grpcPort bypass loopback TCP/ZAP serialization entirely.
func RegisterLocalMasterClient(grpcPort int, client master_pb.HanzoClient, hosts ...string) {
	if grpcPort <= 0 || client == nil {
		return
	}
	localMasterMu.Lock()
	localMasterClients[grpcPort] = &localMasterEntry{
		hosts:  buildLocalHostSet(hosts...),
		client: client,
	}
	localMasterCount.Store(int32(len(localMasterClients)))
	localMasterMu.Unlock()
}

// UnregisterLocalMasterClient removes the in-process master client for grpcPort.
func UnregisterLocalMasterClient(grpcPort int) {
	localMasterMu.Lock()
	delete(localMasterClients, grpcPort)
	localMasterCount.Store(int32(len(localMasterClients)))
	localMasterMu.Unlock()
}

func resolveLocalMasterClient(addr ServerAddress) master_pb.HanzoClient {
	if addr == "" || localMasterCount.Load() == 0 {
		return nil
	}
	grpcAddr := addr.ToGrpcAddress()
	host, portStr, err := net.SplitHostPort(grpcAddr)
	if err != nil {
		return nil
	}
	port, err := strconv.Atoi(portStr)
	if err != nil {
		return nil
	}
	localMasterMu.RLock()
	entry := localMasterClients[port]
	if entry != nil {
		if _, ok := entry.hosts[host]; ok {
			c := entry.client
			localMasterMu.RUnlock()
			return c
		}
	}
	localMasterMu.RUnlock()
	return nil
}
