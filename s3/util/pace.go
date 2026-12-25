package util

import (
	"sync"
	"time"
)

// paceSlack is how far behind its rate a Pace may catch up at once: enough to
// cover a sleep that ran long, too little to be a burst.
const paceSlack = 10 * time.Millisecond

// Pace holds all who write through it to one rate together, from the first byte.
// It books each write in turn and sleeps the writer until its bytes are due,
// holding no lock while it sleeps. A nil Pace is unlimited.
type Pace struct {
	rate int64 // bytes per second

	mu   sync.Mutex
	paid time.Time // when everything booked so far is due
}

// NewPace returns a Pace of bytesPerSecond, or nil, unlimited, for 0 or less.
func NewPace(bytesPerSecond int64) *Pace {
	if bytesPerSecond <= 0 {
		return nil
	}
	return &Pace{rate: bytesPerSecond}
}

// Rate is the pace in bytes per second, 0 when unlimited.
func (p *Pace) Rate() int64 {
	if p == nil {
		return 0
	}
	return p.rate
}

// Charge books n bytes and returns how long until they are due. It does not
// sleep: a caller that may not wait, such as one holding a lock, leaves the wait
// to whoever books next.
func (p *Pace) Charge(n int64) time.Duration {
	if p == nil || n <= 0 {
		return 0
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	now := time.Now()
	if earliest := now.Add(-paceSlack); p.paid.Before(earliest) {
		p.paid = earliest
	}
	p.paid = p.paid.Add(time.Duration(float64(n) / float64(p.rate) * float64(time.Second)))
	return p.paid.Sub(now)
}

// Wait books n bytes and sleeps until they are due.
func (p *Pace) Wait(n int64) {
	if due := p.Charge(n); due > 0 {
		time.Sleep(due)
	}
}
