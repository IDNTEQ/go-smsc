package gateway

import (
	"sync"
	"time"
)

// Levels of a session event.
const (
	EventOK   = "ok"
	EventInfo = "info"
	EventWarn = "warn"
	EventCrit = "crit"
)

// SessionEvent is one line of the dashboard's session events: binds, unbinds,
// refusals, pools going up or down, queue actions.
type SessionEvent struct {
	TS    time.Time `json:"ts"`
	Level string    `json:"level"`
	Text  string    `json:"text"`
}

// eventLogSize is how many events are kept.
const eventLogSize = 30

// EventLog keeps the last session events, newest first. Safe for concurrent use.
type EventLog struct {
	mu   sync.Mutex
	ring [eventLogSize]SessionEvent
	next int
	n    int
}

// NewEventLog returns an empty event log.
func NewEventLog() *EventLog { return &EventLog{} }

// Add records an event now.
func (l *EventLog) Add(level, text string) {
	if l == nil {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.ring[l.next] = SessionEvent{TS: time.Now().UTC(), Level: level, Text: text}
	l.next = (l.next + 1) % eventLogSize
	if l.n < eventLogSize {
		l.n++
	}
}

// List returns the events, newest first.
func (l *EventLog) List() []SessionEvent {
	if l == nil {
		return []SessionEvent{}
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	out := make([]SessionEvent, 0, l.n)
	for i := 1; i <= l.n; i++ {
		out = append(out, l.ring[(l.next-i+eventLogSize)%eventLogSize])
	}
	return out
}
