package main

import (
	"fmt"
	"math/rand/v2"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	workers        = 8
	queueLength    = 2000
	queueBytes     = 64 << 20
	giveUpAfter    = 10 * time.Second
	settleWithin   = 30 * time.Second
	confirmations  = 3
	repeats        = 20
	reportedEnough = 5
	slowSamples    = 50
	slowFactor     = 3
	slowAtLeast    = 2 * time.Millisecond
	keepTimings    = 1000
	shapeLimit     = 2000
	doubtsLimit    = 200
	oftenDiffers   = 20
	enoughChecked  = 50
)

// job is one read the live database has already answered.
type job struct {
	sql     string
	key     string
	args    []string
	request []byte
	live    *result
	size    int64

	// readable is request asking for text results.
	readable []byte
	// readableAs is readable for a rewritten query with the same values.
	readableAs func(sql string) []byte

	started   time.Time
	tries     int
	disagreed int
	timeouts  int
	refusals  int
}

type finding struct {
	Query   string   `json:"query"`
	Kind    string   `json:"kind"`
	Count   int      `json:"count"`
	Args    []string `json:"example_args,omitempty"`
	Rows    string   `json:"rows_compared"`
	OnlyOld []string `json:"only_first,omitempty"`
	OnlyNew []string `json:"only_second,omitempty"`
}

type slowQuery struct {
	Query   string  `json:"query"`
	Samples int     `json:"samples"`
	OldMs   float64 `json:"unchanged_ms"`
	NewMs   float64 `json:"changed_ms"`
}

type report struct {
	Verdict   string                `json:"verdict"`
	Why       []string              `json:"why"`
	Reads     int                   `json:"reads"`
	Checked   int                   `json:"checked"`
	Matched   int                   `json:"matched"`
	TimingGap int                   `json:"timing_gaps"`
	AskedLive int                   `json:"asked_live_again"`
	Harmless  map[string]int        `json:"harmless"`
	Unchecked map[string]int        `json:"unchecked"`
	Waiting   int                   `json:"waiting"`
	Copies    map[string]copyHealth `json:"copies"`
	Problems  []*finding            `json:"problems"`
	Unsure    []*finding            `json:"unsure"`
	Slow      []slowQuery           `json:"slow"`
	Rare      []slowQuery           `json:"too_rare_to_time"`
	NeverRead []string              `json:"tables_never_read"`
}

// shape gathers what is known about one query across all its values.
type shape struct {
	sql          string
	checked      int
	gaps         int
	old, changed []time.Duration
}

type checker struct {
	jobs chan *job
	// suspects holds reads to look at again. They go first: when the copies
	// are slow, a full queue would otherwise push out the reads that matter.
	suspects  chan *job
	doubts    chan *job
	heldBytes atomic.Int64
	oldCopy   func() *copyConn
	newCopy   func() *copyConn
	monitor   *monitor

	mu        sync.Mutex
	reads     int
	matched   int
	timingGap int
	askedLive int
	harmless  map[string]int
	unchecked map[string]int
	problems  map[string]*finding
	unsure    map[string]*finding
	shapes    map[string]*shape
}

func newChecker(live, oldCopy, newCopy func() *copyConn) *checker {
	c := &checker{
		jobs:      make(chan *job, queueLength),
		suspects:  make(chan *job, queueLength),
		doubts:    make(chan *job, doubtsLimit),
		oldCopy:   oldCopy,
		newCopy:   newCopy,
		monitor:   newMonitor(),
		harmless:  map[string]int{},
		unchecked: map[string]int{},
		problems:  map[string]*finding{},
		unsure:    map[string]*finding{},
		shapes:    map[string]*shape{},
	}
	c.monitor.watch(live(), oldCopy(), newCopy())
	for range workers {
		go c.work()
	}
	// Only one, so the live database never gets more than one extra query at
	// a time.
	go func() {
		live, old := live(), oldCopy()
		for j := range c.doubts {
			c.askLiveAgain(j, live, old)
		}
	}()
	return c
}

func (c *checker) skip(reason string, reads int) {
	c.mu.Lock()
	c.reads += reads
	c.unchecked[reason] += reads
	c.mu.Unlock()
}

// submit never waits. The app's connection calls it, so a full queue costs a
// check rather than time.
func (c *checker) submit(j *job) {
	j.size = int64(len(j.request) + len(j.readable))
	for _, row := range j.live.rows {
		j.size += int64(len(row))
	}
	j.key = shapeKey(j.sql)
	j.started = time.Now()
	if c.heldBytes.Load()+j.size > queueBytes {
		c.skip("copies fell behind", 1)
		return
	}
	c.mu.Lock()
	c.reads++
	c.mu.Unlock()
	c.heldBytes.Add(j.size)
	c.enqueue(c.jobs, j)
}

func (c *checker) enqueue(queue chan *job, j *job) {
	select {
	case queue <- j:
	default:
		c.drop(j, "copies fell behind")
	}
}

func (c *checker) drop(j *job, reason string) {
	c.finish(j, func() {
		if j.disagreed > 0 && c.problems[j.key] == nil {
			note(c.unsure, j, "the copies differed, but this could not be confirmed", &result{}, &result{})
			return
		}
		c.unchecked[reason]++
	})
}

func (c *checker) finish(j *job, record func()) {
	c.heldBytes.Add(-j.size)
	c.mu.Lock()
	record()
	c.mu.Unlock()
}

func (c *checker) again(j *job, reason string) {
	limit := giveUpAfter
	if j.disagreed > 0 {
		limit = settleWithin
	}
	if time.Since(j.started) > limit {
		c.drop(j, reason)
		return
	}
	wait := min(20*time.Millisecond<<min(j.tries, 5), 500*time.Millisecond)
	j.tries++
	time.AfterFunc(wait/2+rand.N(wait), func() { c.enqueue(c.suspects, j) })
}

func (c *checker) next() *job {
	select {
	case j := <-c.suspects:
		return j
	default:
	}
	select {
	case j := <-c.suspects:
		return j
	case j := <-c.jobs:
		return j
	}
}

func (c *checker) work() {
	old, changed := c.oldCopy(), c.newCopy()
	for {
		c.check(c.next(), old, changed)
	}
}

// passing reports whether an error says something about the moment rather
// than the query: lost connections, conflicts, limits and shutdowns.
func passing(code string) bool {
	if len(code) < 2 {
		return false
	}
	switch code[:2] {
	case "08", "25", "40", "53", "55", "57", "58":
		return true
	}
	return false
}

// refuses reports whether an error rejects the query itself, such as a missing
// column or permission. No data can make such a query work, so it counts even
// on a copy that is behind.
func refuses(code string) bool { return strings.HasPrefix(code, "42") }

const (
	readOnly = "25006"
	timedOut = "57014"
)

func (c *checker) check(j *job, oldConn, newConn *copyConn) {
	if c.alreadyReported(j.key) {
		c.drop(j, "same query already reported")
		return
	}

	// On a retry the unchanged copy is asked twice, to see whether it agrees
	// with itself. The last round also fetches text, so a problem can be shown.
	askOld, askNew := [][]byte{j.request}, [][]byte{j.request}
	if j.tries > 0 {
		askOld = append(askOld, j.request)
	}
	if j.disagreed == confirmations-1 {
		askOld, askNew = append(askOld, j.readable), append(askNew, j.readable)
	}
	var old, changed reply
	done := make(chan struct{})
	go func() { old = oldConn.ask(askOld...); close(done) }()
	changed = newConn.ask(askNew...)
	<-done
	if old.err != nil || changed.err != nil {
		c.again(j, "a copy was not reachable")
		return
	}
	was, now := old.answers[0], changed.answers[0]

	if was.errCode == readOnly || now.errCode == readOnly {
		c.drop(j, "the read also writes")
		return
	}
	if refuses(now.errCode) && was.errCode == "" && j.live.errCode == "" {
		if j.refusals++; j.refusals < confirmations {
			c.again(j, "refused by the changed copy once")
			return
		}
		c.conclude(j, problem, "error: "+now.errText, was, now)
		return
	}
	if reason, wait := c.monitor.doubt(time.Now()); wait {
		c.again(j, reason)
		return
	} else if reason != "" {
		c.drop(j, reason)
		return
	}
	if j.tries == 0 {
		c.recordTimes(j, old.took, changed.took)
	}
	if now.errCode == timedOut || was.errCode == timedOut {
		c.tooLong(j, was, now, old.took)
		return
	}
	if passing(was.errCode) || passing(now.errCode) {
		c.again(j, "a copy was not reachable")
		return
	}

	q := readShape(j.sql)
	if ok, reordered := agrees(q, j.live, now); ok {
		c.passed(j, reordered)
		return
	}
	if was.errCode != "" && now.errCode == "" && j.live.errCode == "" {
		if j.tries >= confirmations {
			c.drop(j, "fails on the unchanged copy")
		} else {
			c.again(j, "fails on the unchanged copy")
		}
		return
	}
	if !samePosition(old.before, old.after, changed.before, changed.after) {
		c.again(j, "copies never lined up")
		return
	}
	if j.tries > 0 {
		if ok, _ := agrees(q, was, old.answers[1]); !ok {
			c.finish(j, func() { c.mark(j).checked++; c.harmless["answer changes every time"]++ })
			return
		}
	}
	verdict, why := judge(q, was, now)
	if verdict == same {
		j.disagreed = 0
		// Both copies agree, but not with what the app was told.
		select {
		case c.doubts <- j:
		default:
			c.drop(j, "too many differences to ask the live database about")
		}
		return
	}
	// Postgres moves the position a moment before the data becomes visible,
	// so one disagreement is not proof.
	j.disagreed++
	if j.disagreed < confirmations {
		c.again(j, "difference not confirmed in time")
		return
	}
	if verdict == problem || verdict == unsure {
		steady, err := c.answersSteadily(q, j, oldConn)
		if err != nil {
			c.again(j, "a copy was not reachable")
			return
		}
		if !steady {
			verdict, why = harmless, "answer changes every time"
		}
	}
	if verdict == unsure {
		verdict, why = settleOrder(q, j, why, func(request []byte) (*result, *result, bool) {
			var a, b reply
			done := make(chan struct{})
			go func() { a = oldConn.ask(request); close(done) }()
			b = newConn.ask(request)
			<-done
			if a.err != nil || b.err != nil || !samePosition(a.before, a.after, b.before, b.after) {
				return nil, nil, false
			}
			return a.answers[0], b.answers[0], true
		})
	}
	c.conclude(j, verdict, why, old.answers[len(askOld)-1], changed.answers[len(askNew)-1])
}

// settleOrder decides about rows that moved when the query does not return
// what it sorts by. It asks both sides again for the sort columns as well.
func settleOrder(q queryShape, j *job, why string, ask func(request []byte) (*result, *result, bool)) (verdict, string) {
	sql, keys, ok := withSortKeys(j.sql)
	if !ok {
		return unsure, why
	}
	q.keys = keys
	request := j.readableAs(sql)
	differed := 0
	for try := range 10 {
		if try > 0 {
			time.Sleep(20 * time.Millisecond)
		}
		a, b, ok := ask(request)
		if !ok {
			continue
		}
		if a.errCode != "" || b.errCode != "" {
			break
		}
		verdict, found := judge(q, a, b)
		if verdict != problem {
			return harmless, "tied rows in another order"
		}
		if differed++; differed == confirmations {
			return problem, found
		}
	}
	return unsure, why
}

// answersSteadily asks one copy many times about the same frozen data. A query
// that then changes its own answer cannot be compared.
func (c *checker) answersSteadily(q queryShape, j *job, conn *copyConn) (bool, error) {
	answers, err := conn.repeat(j.request, repeats)
	if err != nil {
		return false, err
	}
	for _, a := range answers[1:] {
		if ok, _ := agrees(q, answers[0], a); !ok {
			return false, nil
		}
	}
	return true, nil
}

func (c *checker) tooLong(j *job, was, now *result, oldTook time.Duration) {
	if now.errCode != timedOut {
		c.drop(j, "took too long on the unchanged copy")
		return
	}
	if was.errCode == timedOut {
		c.drop(j, "took too long on both copies")
		return
	}
	if j.timeouts++; j.timeouts < 2 {
		c.again(j, "took too long on the changed copy once")
		return
	}
	c.conclude(j, problem, fmt.Sprintf("no answer in %v, the unchanged copy took %.1f ms", copyLimit, ms(oldTook)), was, now)
}

// askLiveAgain settles whether two copies that agree are both right. If the
// live database gives the same answer twice, and a copy that has everything
// from before the first gives another, the copies are wrong.
func (c *checker) askLiveAgain(j *job, live, old *copyConn) {
	if reason, _ := c.monitor.doubt(time.Now()); reason != "" {
		c.drop(j, reason)
		return
	}
	if c.alreadyReported(j.key) {
		c.drop(j, "same query already reported")
		return
	}
	c.mu.Lock()
	c.askedLive++
	c.mu.Unlock()
	q := readShape(j.sql)
	reason := "live answer kept changing"
	for differed := 0; time.Since(j.started) < giveUpAfter; time.Sleep(20 * time.Millisecond) {
		// The last round also fetches text, so a problem can be shown.
		ask := [][]byte{j.request}
		if differed == confirmations-1 {
			ask = append(ask, j.readable)
		}
		first := live.ask(j.request)
		if first.err != nil || passing(first.answers[0].errCode) {
			c.drop(j, "live database could not be asked again")
			return
		}
		if (first.answers[0].errCode == "") != (j.live.errCode == "") {
			c.drop(j, "depends on the app's own session")
			return
		}
		copied, ok := askWhenReached(old, first.after.reached(), j, ask)
		if !ok {
			c.drop(j, "copies did not catch up with the live database")
			return
		}
		second := live.ask(ask...)
		if second.err != nil || passing(second.answers[0].errCode) {
			c.drop(j, "live database could not be asked again")
			return
		}
		is, was := second.answers[0], copied.answers[0]
		if ok, _ := agrees(q, first.answers[0], is); !ok {
			continue
		}
		if ok, _ := agrees(q, is, was); ok {
			c.finish(j, func() {
				s := c.mark(j)
				s.checked++
				s.gaps++
				c.matched++
				c.timingGap++
			})
			return
		}
		verdict, why := judge(q, is, was)
		if differed++; differed < confirmations {
			reason = "difference not confirmed in time"
			continue
		}
		if verdict == problem || verdict == unsure {
			steady, err := c.answersSteadily(q, j, old)
			if err != nil {
				c.drop(j, "a copy was not reachable")
				return
			}
			if !steady {
				verdict, why = harmless, "answer changes every time"
			} else if verdict == unsure {
				verdict, why = settleOrder(q, j, why, func(request []byte) (*result, *result, bool) {
					a := live.ask(request)
					if a.err != nil || a.answers[0].errCode != "" {
						return nil, nil, false
					}
					b, ok := askWhenReached(old, a.after.reached(), j, [][]byte{request})
					if !ok {
						return nil, nil, false
					}
					again := live.ask(request)
					if again.err != nil || !slices.Equal(a.answers[0].rows, again.answers[0].rows) {
						return nil, nil, false
					}
					return a.answers[0], b.answers[0], true
				})
			}
			if verdict == problem || verdict == unsure {
				why = "both copies differ from the live database: " + why
			}
		}
		c.conclude(j, verdict, why, second.answers[1], copied.answers[1])
		return
	}
	c.drop(j, reason)
}

// askWhenReached waits for a copy to have everything up to the given point.
func askWhenReached(copied *copyConn, point uint64, j *job, ask [][]byte) (reply, bool) {
	for time.Since(j.started) < giveUpAfter {
		r := copied.ask(ask...)
		if r.err != nil || passing(r.answers[0].errCode) {
			return r, false
		}
		if r.before.reached() >= point {
			return r, true
		}
		time.Sleep(5 * time.Millisecond)
	}
	return reply{}, false
}

func (c *checker) passed(j *job, reordered bool) {
	c.finish(j, func() {
		c.mark(j).checked++
		if reordered {
			c.harmless["rows in another order, none was asked for"]++
		} else {
			c.matched++
		}
	})
}

func (c *checker) conclude(j *job, v verdict, why string, old, changed *result) {
	c.finish(j, func() {
		switch v {
		case harmless:
			c.mark(j).checked++
			c.harmless[why]++
		case problem:
			c.mark(j).checked++
			note(c.problems, j, why, old, changed)
		case unsure:
			note(c.unsure, j, why, old, changed)
		}
	})
}

// mark finds the shape a job belongs to. Past the limit new ones share an
// entry that is not kept, so an app that never repeats a query cannot fill
// the memory. The lock must be held.
func (c *checker) mark(j *job) *shape {
	s := c.shapes[j.key]
	if s == nil {
		s = &shape{sql: j.sql}
		if len(c.shapes) < shapeLimit {
			c.shapes[j.key] = s
		}
	}
	return s
}

func note(into map[string]*finding, j *job, why string, old, changed *result) {
	f := into[j.key]
	if f == nil {
		onlyOld, onlyNew := difference(old.rows, changed.rows)
		f = &finding{Query: j.sql, Kind: why, Args: j.args, Rows: sideNames(why),
			OnlyOld: readable(onlyOld), OnlyNew: readable(onlyNew)}
		into[j.key] = f
	}
	f.Count++
}

func sideNames(why string) string {
	if strings.HasPrefix(why, "both copies") {
		return "live, copies"
	}
	return "unchanged, changed"
}

func readable(rows []string) []string {
	var out []string
	for _, row := range rows[:min(len(rows), 3)] {
		line := ""
		for i, v := range values([]byte(row)) {
			if i > 0 {
				line += " | "
			}
			line += v
		}
		out = append(out, line)
	}
	return out
}

func (c *checker) alreadyReported(key string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	f := c.problems[key]
	return f != nil && f.Count >= reportedEnough
}

func (c *checker) recordTimes(j *job, old, changed time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	s := c.mark(j)
	if len(s.old) == keepTimings {
		i := rand.IntN(keepTimings)
		s.old[i], s.changed[i] = old, changed
		return
	}
	s.old, s.changed = append(s.old, old), append(s.changed, changed)
}

func median(d []time.Duration) time.Duration {
	d = slices.Clone(d)
	slices.Sort(d)
	return d[len(d)/2]
}

func (c *checker) report() report {
	c.mu.Lock()
	defer c.mu.Unlock()
	r := report{Reads: c.reads, Matched: c.matched, TimingGap: c.timingGap, AskedLive: c.askedLive,
		Harmless: map[string]int{}, Unchecked: map[string]int{}, Copies: c.monitor.health(time.Now()),
		Problems: []*finding{}, Unsure: []*finding{}, Slow: []slowQuery{}, Rare: []slowQuery{}, Why: []string{}}
	r.Checked = c.matched
	r.Waiting = c.reads - c.matched
	for k, n := range c.harmless {
		r.Harmless[k] = n
		r.Checked += n
		r.Waiting -= n
	}
	for k, n := range c.unchecked {
		r.Unchecked[k] = n
		r.Waiting -= n
	}
	for _, f := range c.problems {
		copied := *f
		r.Problems = append(r.Problems, &copied)
		r.Checked += f.Count
		r.Waiting -= f.Count
	}
	for _, f := range c.unsure {
		copied := *f
		r.Unsure = append(r.Unsure, &copied)
		r.Waiting -= f.Count
	}
	var checkedQueries []string
	for key, s := range c.shapes {
		if s.checked > 0 {
			checkedQueries = append(checkedQueries, s.sql)
		}
		if s.gaps >= oftenDiffers && 2*s.gaps > s.checked {
			r.Unsure = append(r.Unsure, &finding{Query: s.sql, Count: s.gaps,
				Kind: "the app is often told something else than the tool, on the same database"})
		}
		if len(s.old) == 0 {
			continue
		}
		old, changed := median(s.old), median(s.changed)
		timed := slowQuery{s.sql, len(s.old), ms(old), ms(changed)}
		if len(s.old) < slowSamples {
			if c.problems[key] == nil {
				r.Rare = append(r.Rare, timed)
			}
		} else if changed > slowFactor*old && changed-old > slowAtLeast {
			r.Slow = append(r.Slow, timed)
		}
	}
	r.NeverRead = c.monitor.neverRead(checkedQueries)
	r.decide(c.monitor)
	return r
}

// decide sums up. It never says safe: at best nothing wrong was found in what
// could be checked.
func (r *report) decide(m *monitor) {
	stopped := r.Copies["changed"].State == stateStopped && r.Copies["unchanged"].State == stateOK
	if stopped || len(r.Problems)+len(r.Slow) > 0 {
		r.Verdict = "do not switch"
		if stopped {
			r.Why = append(r.Why, "the changed copy stopped taking in changes, the unchanged one did not")
		}
		if n := len(r.Problems); n > 0 {
			r.Why = append(r.Why, counted(n, "query", "queries")+" gave a wrong answer, an error or none")
		}
		if n := len(r.Slow); n > 0 {
			r.Why = append(r.Why, counted(n, "query is", "queries are")+" much slower")
		}
		return
	}
	if r.Reads == 0 {
		r.Why = append(r.Why, "no reads were seen")
	} else if 100*r.Checked < enoughChecked*r.Reads {
		r.Why = append(r.Why, fmt.Sprintf("only %d%% of reads could be checked", 100*r.Checked/r.Reads))
	}
	if reason, _ := m.doubt(time.Now()); reason != "" {
		r.Why = append(r.Why, reason)
	}
	for name, h := range r.Copies {
		if h.State == stateDown {
			r.Why = append(r.Why, name+" copy is not reachable")
		}
	}
	if n := len(r.Unsure); n > 0 {
		r.Why = append(r.Why, counted(n, "query", "queries")+" could not be judged")
	}
	r.Verdict = "no problems in what was checked"
	if len(r.Why) > 0 {
		r.Verdict = "not enough proof"
	}
}

func counted(n int, one, many string) string {
	if n == 1 {
		many = one
	}
	return fmt.Sprintf("%d %s", n, many)
}

func ms(d time.Duration) float64 { return float64(d.Microseconds()) / 1000 }
