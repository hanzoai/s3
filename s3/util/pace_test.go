package util

import (
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

// Many writers, each too short-lived to be measured alone, stay at the pace
// together, over every second and from the first byte.
func TestPaceHoldsManySmallWritersTogether(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const rate, write, writers, writes = 5 << 20, 64 << 10, 75, 4
		p := NewPace(rate)
		start := time.Now()
		var (
			mu     sync.Mutex
			wg     sync.WaitGroup
			second = map[int]int{}
		)
		for range writers {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for range writes {
					p.Wait(write)
					mu.Lock()
					second[int(time.Since(start)/time.Second)] += write
					mu.Unlock()
				}
			}()
		}
		wg.Wait()

		total := writers * writes * write
		want := time.Duration(float64(total)/rate*float64(time.Second)) - paceSlack
		if took := time.Since(start); took < want || took > want+100*time.Millisecond {
			t.Fatalf("%d bytes took %v, want %v", total, took, want)
		}
		for s, n := range second {
			if n > rate+rate/100+write {
				t.Fatalf("second %d carried %d bytes, pace is %d", s, n, rate)
			}
		}
	})
}

func TestPaceSavesNoBurstWhileIdle(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := NewPace(1 << 20)
		p.Wait(1 << 20)
		time.Sleep(time.Hour)
		start := time.Now()
		p.Wait(1 << 20)
		if took := time.Since(start); took < time.Second-paceSlack {
			t.Fatalf("1 MiB after an idle hour took %v, want a second", took)
		}
	})
}

// A charge does not sleep, and the next writer waits for it.
func TestPaceChargeIsPaidByTheNext(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := NewPace(1 << 20)
		start := time.Now()
		p.Charge(2 << 20)
		if waited := time.Since(start); waited != 0 {
			t.Fatalf("Charge slept %v", waited)
		}
		p.Wait(1 << 20)
		if waited := time.Since(start); waited < 3*time.Second-paceSlack {
			t.Fatalf("the next writer waited %v, want 3s", waited)
		}
	})
}

func TestNoPaceIsUnlimited(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := NewPace(0)
		start := time.Now()
		p.Wait(1 << 40)
		if p != nil || p.Rate() != 0 || time.Since(start) != 0 {
			t.Fatalf("rate 0 limited the writer for %v", time.Since(start))
		}
	})
}
