package main

import (
	"fmt"
	"maps"
	"regexp"
	"slices"
	"sync"
	"time"
)

// Tick hooks let a feature add work to the ticker's pass without editing
// Ticker.once: a noun that needs the single driver (expiring decisions,
// delivering held messages at rest, releasing leases) registers a hook from
// init, and once runs every hook exactly once per successful pass, after
// the per-thread, job and schedule work and before the coordinator, inbox
// runner and desk are woken, so what a hook changed is seen by them in the
// same pass. With no hook registered the pass is what it was.

// tickPass is what one pass observed, handed to every hook. Each hook gets
// its own shallow copy: the slices and the agent map are new, so a hook can
// reorder, replace or drop entries without the pass or the next hook seeing
// it, but what the entries point to (a Thread's Agent, a Bead's labels) is
// shared and read-only to hooks.
type tickPass struct {
	Now            time.Time
	Threads        []Thread
	AllBeads       []Bead
	Agents         map[string]Agent
	AgentsComplete bool
}

// tickHook is one registered hook. Run's error is logged and never fails
// the pass; a panic is recovered and logged, so a faulty hook cannot stop
// the ticker or the hooks after it.
type tickHook struct {
	Name string
	Run  func(t Ticker, p tickPass) error
}

var tickHookNameRE = regexp.MustCompile(`^[a-z][a-z0-9_.-]{0,47}$`)

var (
	tickHooksMu sync.RWMutex
	tickHooks   []tickHook
)

// registerTickHook adds h, run in registration order. It panics on a bad or
// duplicate name or a nil Run; call it from init.
func registerTickHook(h tickHook) {
	if !tickHookNameRE.MatchString(h.Name) {
		panic(fmt.Sprintf("tickhooks: invalid hook name %q", h.Name))
	}
	if h.Run == nil {
		panic(fmt.Sprintf("tickhooks: hook %q has no Run", h.Name))
	}
	tickHooksMu.Lock()
	defer tickHooksMu.Unlock()
	if slices.ContainsFunc(tickHooks, func(x tickHook) bool { return x.Name == h.Name }) {
		panic(fmt.Sprintf("tickhooks: %q is already registered", h.Name))
	}
	tickHooks = append(tickHooks, h)
}

// registeredTickHooks is a snapshot of the hooks, in run order.
func registeredTickHooks() []tickHook {
	tickHooksMu.RLock()
	defer tickHooksMu.RUnlock()
	return slices.Clone(tickHooks)
}

// runTickHooks runs every registered hook once over p. Ticker.once calls it
// once per successful pass.
func (t Ticker) runTickHooks(p tickPass) {
	for _, h := range registeredTickHooks() {
		hp := p
		hp.Threads = slices.Clone(p.Threads)
		hp.AllBeads = slices.Clone(p.AllBeads)
		hp.Agents = maps.Clone(p.Agents)
		if err := runTickHook(t, h, hp); err != nil {
			t.log.Printf("tick hook %s: %v", h.Name, err)
		}
	}
}

func runTickHook(t Ticker, h tickHook, p tickPass) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("panic: %v", r)
		}
	}()
	return h.Run(t, p)
}
