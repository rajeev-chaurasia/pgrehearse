package main

import (
	"encoding/binary"
	"strings"
	"testing"
)

// The worked example from RFC 7677, section 3.
func TestScram(t *testing.T) {
	s := scram{password: "pencil", nonce: "rOprNGfwEbeRWgbNEkqO", firstBare: "n=user,r=rOprNGfwEbeRWgbNEkqO"}
	first := "r=rOprNGfwEbeRWgbNEkqO%hvYDpWUa2RaTCAfuxFIlj)hNlF$k0,s=W22ZaJ0SNY7soEsUEjb6gQ==,i=4096"
	final, err := s.final(first)
	want := "c=biws,r=rOprNGfwEbeRWgbNEkqO%hvYDpWUa2RaTCAfuxFIlj)hNlF$k0,p=dHzbZapWIk4jUhN+Ute9ytag9zjfMHgsqmmiz7AndVQ="
	if err != nil || final != want {
		t.Fatalf("got %q %v", final, err)
	}
	if err := s.verify("v=6rriTRBi23WpRR/wtup+mMhUZUn/dB5nLTJRsjl95G4="); err != nil {
		t.Error(err)
	}
	if s.verify("v=AAAA") == nil {
		t.Error("accepted a server that does not know the password")
	}
	if _, err := s.final(strings.Replace(first, "r=rOpr", "r=xxxx", 1)); err == nil {
		t.Error("accepted a reply meant for another sign-in")
	}
}

func prepare(name, sql string) message {
	return message{'P', []byte(name + "\x00" + sql + "\x00\x00\x00")}
}

func bind(name string, format uint16, value []byte) message {
	b := append([]byte("\x00"+name+"\x00"), 0, 1)
	b = binary.BigEndian.AppendUint16(b, format)
	b = binary.BigEndian.AppendUint32(append(b, 0, 1), uint32(len(value)))
	return message{'B', append(append(b, value...), 0, 1, 0, 1)}
}

var execute = message{'E', []byte("\x00\x00\x00\x00\x00")}

func TestStatements(t *testing.T) {
	var s statements
	s.forgetAll()
	steps := []struct {
		name     string
		messages []message
		answer   result
		lost     bool
		sql, why string
	}{
		{"prepare only", []message{prepare("a", "select 1")}, result{parsed: 1}, false, "", ""},
		{"run by name", []message{bind("a", 0, []byte("7")), execute}, result{}, false, "select 1", ""},
		{"a failed prepare keeps the old meaning", []message{prepare("a", "select 2")}, result{errCode: "42P05"}, false, "", ""},
		{"old meaning", []message{bind("a", 0, []byte("7")), execute}, result{}, false, "select 1", ""},
		{"unnamed", []message{prepare("", "select 3")}, result{parsed: 1}, false, "", ""},
		{"unnamed lasts until replaced", []message{bind("", 0, []byte("7")), execute}, result{}, false, "select 3", ""},
		{"close and reuse the name", []message{{'C', []byte("Sa\x00")}, prepare("a", "select 4"), bind("a", 0, nil), execute}, result{parsed: 1}, false, "select 4", ""},
		{"never seen", []message{bind("b", 0, nil), execute}, result{}, false, "", "query was prepared out of sight"},
		{"two at once", []message{bind("a", 0, nil), execute, bind("a", 0, nil), execute}, result{}, false, "select 4", "several queries at once"},
		{"rest of an earlier result", []message{execute}, result{}, false, "", "result read in pieces"},
		{"everything dropped", []message{{'Q', []byte("discard all\x00")}}, result{tags: []string{"DISCARD ALL"}}, false, "discard all", ""},
		{"after the drop", []message{bind("a", 0, nil), execute}, result{}, false, "", "query was prepared out of sight"},
		{"prepare again", []message{prepare("a", "select 5")}, result{parsed: 1}, false, "", ""},
		{"a prepare too large to keep", nil, result{parsed: 1}, true, "", ""},
		{"names can no longer be trusted", []message{bind("a", 0, nil), execute}, result{}, false, "", "query was prepared out of sight"},
	}
	for _, step := range steps {
		j, why := s.replay(&batch{messages: step.messages, answer: step.answer, lostParse: step.lost})
		sql := ""
		if j != nil {
			sql = j.sql
		}
		if sql != step.sql || why != step.why {
			t.Errorf("%s: got %q, %q", step.name, sql, why)
		}
	}
}

func TestArguments(t *testing.T) {
	var s statements
	s.forgetAll()
	eight := binary.BigEndian.AppendUint64(nil, 4242)
	s.replay(&batch{
		messages: []message{prepare("a", "select $1"), {'D', []byte("Sa\x00")}},
		answer:   result{parsed: 1, params: [][]uint32{{20}}},
	})
	j, _ := s.replay(&batch{messages: []message{bind("a", 1, eight), execute}})
	if len(j.args) != 1 || j.args[0] != "4242" {
		t.Errorf("got %q", j.args)
	}
	if len(j.request) != len(j.readable)+2 {
		t.Errorf("text twin should only lose its one result format: %d and %d bytes", len(j.request), len(j.readable))
	}
	// A bind cut short must not panic.
	whole := bind("a", 1, eight).body
	for n := range whole {
		s.replay(&batch{messages: []message{{'B', whole[:n]}}})
	}
}

func TestStatementMemoryIsLimited(t *testing.T) {
	var s statements
	s.forgetAll()
	big := make([]byte, statementLimit/2)
	for _, name := range []string{"a", "b", "c", "a"} {
		s.remember(name, big)
	}
	if s.bytes > statementLimit || len(s.byName) != 2 {
		t.Errorf("holding %d bytes in %d statements", s.bytes, len(s.byName))
	}
}
