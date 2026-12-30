package connector

import (
	"strings"
	"sync"
	"time"

	"github.com/panoti/zca-go/model"
)

// echoes are things that the bridge did in Zalo and that Zalo is about to tell it, but that Matrix knows already.
type echoes struct {
	mu       sync.Mutex
	expected map[string][]time.Time
}

// echoTimeout is how long to wait for one. After that, the same thing was done by the person, on the phone.
const echoTimeout = 20 * time.Second

func (e *echoes) expect(key string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.expected == nil {
		e.expected = map[string][]time.Time{}
	}
	for old, times := range e.expected {
		if time.Since(times[len(times)-1]) > echoTimeout {
			delete(e.expected, old)
		}
	}
	e.expected[key] = append(e.expected[key], time.Now())
}

// seen says whether this was expected, once for each time.
func (e *echoes) seen(key string) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	for times := e.expected[key]; len(times) > 0; {
		first := times[0]
		times = times[1:]
		if len(times) == 0 {
			delete(e.expected, key)
		} else {
			e.expected[key] = times
		}
		if time.Since(first) <= echoTimeout {
			return true
		}
	}
	return false
}

func echoOfText(kind model.ThreadType, chat model.ID, text string) string {
	return "text " + string(portalID(kind, chat)) + " " + strings.TrimSpace(text)
}

func echoOfReaction(message model.ID, icon model.ReactionIcon) string {
	return "reaction " + string(message) + " " + string(icon)
}
