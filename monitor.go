package main

import (
	"slices"
	"strings"
	"sync"
	"time"
)

const (
	watchEvery   = time.Second
	stoppedAfter = 10 * time.Second
	tablesEvery  = time.Minute
)

// monitor compares how far each copy has got with the live database. Two
// copies that both stopped still agree with each other, so agreement alone
// proves nothing.
type monitor struct {
	mu     sync.Mutex
	points []livePoint
	copies map[string]*copyState
	tables []string
	views  map[string][]string
}

type livePoint struct {
	at  time.Time
	lsn uint64
}

type copyState struct {
	reached uint64
	moved   time.Time
	up      bool
}

type copyHealth struct {
	State  string  `json:"state"`
	Behind float64 `json:"seconds_behind"`
}

func newMonitor() *monitor { return &monitor{copies: map[string]*copyState{}} }

// watch gives each database its own loop, so a frozen one cannot hide the
// others.
func (m *monitor) watch(live, oldCopy, newCopy *copyConn) {
	go func() {
		for range time.Tick(watchEvery) {
			if at, _ := live.reached(); at != 0 {
				m.liveIsAt(time.Now(), at)
				m.listTables(live)
			}
		}
	}()
	for _, c := range []*copyConn{oldCopy, newCopy} {
		go func() {
			for range time.Tick(watchEvery) {
				at, ok := c.reached()
				m.copyIsAt(time.Now(), c.server.name, at, ok)
			}
		}()
	}
}

func (m *monitor) liveIsAt(now time.Time, lsn uint64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.points = append(m.points, livePoint{now, lsn})
	// Points far older than a stop takes to notice only serve to say how far
	// behind a copy is, up to ten minutes.
	if len(m.points) > 600 {
		m.points = slices.Delete(m.points, 0, 100)
	}
}

func (m *monitor) copyIsAt(now time.Time, name string, reached uint64, up bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	c := m.copies[name]
	if c == nil {
		c = &copyState{moved: now}
		m.copies[name] = c
	}
	c.up = up
	if up && reached > c.reached {
		c.reached, c.moved = reached, now
	}
}

const (
	stateUnknown = "not seen yet"
	stateOK      = "up to date"
	stateStopped = "stopped updating"
	stateDown    = "not reachable"
)

func (m *monitor) health(now time.Time) map[string]copyHealth {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := map[string]copyHealth{}
	for name, c := range m.copies {
		h := copyHealth{State: stateOK}
		for _, p := range m.points {
			if p.lsn > c.reached {
				h.Behind = now.Sub(p.at).Round(100 * time.Millisecond).Seconds()
				break
			}
		}
		switch {
		case !c.up:
			h.State = stateDown
		case h.Behind > stoppedAfter.Seconds() && now.Sub(c.moved) > stoppedAfter:
			h.State = stateStopped
		}
		out[name] = h
	}
	return out
}

// doubt says why nothing can be counted as checked right now, if anything.
// wait is true while it is only too early to tell.
func (m *monitor) doubt(now time.Time) (reason string, wait bool) {
	m.mu.Lock()
	n := len(m.points)
	stale := n > 0 && now.Sub(m.points[n-1].at) > stoppedAfter
	seen := len(m.copies)
	m.mu.Unlock()
	switch {
	case n == 0 || seen < 2:
		return "live database's progress is not visible", true
	case stale:
		return "live database's progress is not visible", false
	}
	for _, h := range m.health(now) {
		if h.State == stateStopped {
			return "a copy stopped updating", false
		}
	}
	return "", false
}

func (m *monitor) listTables(live *copyConn) {
	m.mu.Lock()
	due := len(m.points)%int(tablesEvery/watchEvery) == 1
	m.mu.Unlock()
	if !due {
		return
	}
	tables, err := live.query(`select c.relname from pg_class c join pg_namespace n on n.oid = c.relnamespace
		where c.relkind in ('r', 'p') and not c.relispartition
		and n.nspname !~ '^pg_' and n.nspname <> 'information_schema' order by 1`)
	if err != nil {
		return
	}
	uses, err := live.query(`select distinct v.relname, t.relname from pg_rewrite r
		join pg_class v on v.oid = r.ev_class
		join pg_depend d on d.classid = 'pg_rewrite'::regclass and d.objid = r.oid and d.refclassid = 'pg_class'::regclass
		join pg_class t on t.oid = d.refobjid where t.oid <> v.oid`)
	if err != nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.tables, m.views = nil, map[string][]string{}
	for _, row := range tables {
		m.tables = append(m.tables, row[0])
	}
	for _, row := range uses {
		m.views[row[0]] = append(m.views[row[0]], row[1])
	}
}

// neverRead lists tables that no checked query names, directly or through a
// view. A table read only inside a function is listed too.
func (m *monitor) neverRead(queries []string) []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	named := map[string]bool{}
	var name func(string)
	name = func(s string) {
		if !named[s] {
			named[s] = true
			for _, inside := range m.views[s] {
				name(inside)
			}
		}
	}
	for _, sql := range queries {
		for _, word := range tokens(sql) {
			name(word)
		}
	}
	out := []string{}
	for _, t := range m.tables {
		if !named[t] && !slices.Contains(out, t) && !named[strings.ToLower(t)] {
			out = append(out, t)
		}
	}
	return out
}
