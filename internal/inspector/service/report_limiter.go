package service

import (
	"VPSBenchmarkBackend/internal/common"
	"fmt"
	"sync"
	"time"
)

type reportLimiter struct {
	mu   sync.Mutex
	next map[int64]time.Time
}

func (l *reportLimiter) run(hostID int64, interval time.Duration, save func() error) error {
	l.mu.Lock()
	if l.next == nil {
		l.next = make(map[int64]time.Time)
	}
	now := time.Now()
	if next, exists := l.next[hostID]; exists && (next.IsZero() || now.Before(next)) {
		l.mu.Unlock()
		return &common.RateLimitExceededError{Message: fmt.Sprintf("put data too frequently, please wait %d seconds", int(interval.Seconds()))}
	}
	l.next[hostID] = time.Time{}
	l.mu.Unlock()

	err := save()
	l.mu.Lock()
	defer l.mu.Unlock()
	if err != nil {
		delete(l.next, hostID)
	} else {
		l.next[hostID] = time.Now().Add(interval)
	}
	return err
}
