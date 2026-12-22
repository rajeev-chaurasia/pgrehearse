package main

import "testing"

func TestSuspectsGoFirst(t *testing.T) {
	c := &checker{jobs: make(chan *job, 2), suspects: make(chan *job, 2), unchecked: map[string]int{}}
	suspect := &job{sql: "suspect"}
	for range 3 {
		c.enqueue(c.jobs, &job{sql: "ordinary"})
	}
	c.enqueue(c.suspects, suspect)
	if c.unchecked["copies fell behind"] != 1 {
		t.Errorf("unchecked %v, want only the third ordinary read", c.unchecked)
	}
	if got := c.next(); got != suspect {
		t.Errorf("got the %s read first", got.sql)
	}
}

func TestUnsettledDifferenceIsReported(t *testing.T) {
	c := &checker{monitor: newMonitor(), unchecked: map[string]int{}, problems: map[string]*finding{},
		unsure: map[string]*finding{}, reads: 100, matched: 99}
	c.drop(&job{sql: "select 1", key: "select ?", disagreed: 1}, "difference not confirmed in time")
	if r := c.report(); len(r.Unsure) != 1 || r.Verdict != "not enough proof" {
		t.Errorf("verdict %q, unsure %v", r.Verdict, r.Unsure)
	}
}
