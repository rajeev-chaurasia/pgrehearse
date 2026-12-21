package main

import (
	"encoding/binary"
	"slices"
	"testing"
)

func row(cols ...string) string {
	b := binary.BigEndian.AppendUint16(nil, uint16(len(cols)))
	for _, c := range cols {
		b = binary.BigEndian.AppendUint32(b, uint32(len(c)))
		b = append(b, c...)
	}
	return string(b)
}

func answer(fields []string, rows ...string) *result {
	return &result{fields: fields, rows: rows}
}

func TestJudge(t *testing.T) {
	f := []string{"id", "at"}
	a, b, c, d := row("1", "mon"), row("2", "tue"), row("3", "tue"), row("4", "tue")
	cases := []struct {
		name, sql string
		old, new  *result
		want      verdict
	}{
		{"same", "select id, at from p", answer(f, a, b), answer(f, a, b), same},
		{"no order asked", "select id, at from p", answer(f, a, b), answer(f, b, a), harmless},
		{"order asked and lost", "select id, at from p order by id", answer(f, a, b), answer(f, b, a), problem},
		{"tied rows swap", "select id, at from p order by at", answer(f, b, c), answer(f, c, b), harmless},
		{"sort column hidden", "select id, at from p order by lower(x)", answer(f, a, b), answer(f, b, a), unsure},
		{"row missing", "select id, at from p where id = $1", answer(f, a), answer(f), problem},
		{"extra row", "select id, at from p order by id", answer(f, a), answer(f, a, a), problem},
		{"value changed", "select id, at from p", answer(f, a), answer(f, row("1", "wed")), problem},
		{"limit without order", "select id, at from p limit 1", answer(f, a), answer(f, b), harmless},
		{"tie at the cut", "select id, at from p order by at limit 2", answer(f, a, b), answer(f, a, d), harmless},
		{"value changed above the cut", "select id, at from p order by at limit 2", answer(f, a, b), answer(f, row("9", "mon"), b), problem},
		{"row lost above the cut", "select id, at from p order by at limit 2", answer(f, a, b), answer(f, b, c), problem},
		{"error on the changed copy", "select f(1)", answer(f, a), &result{errCode: "42883"}, problem},
		{"limit hidden in a string", "select id, at from p where note = 'x limit 1'", answer(f, a), answer(f, b), problem},
		{"limit hidden in a subquery", "select count(*) from (select 1 from p limit 5) x", answer(f, a), answer(f, b), harmless},
	}
	for _, c := range cases {
		if got, why := judge(readShape(c.sql), c.old, c.new); got != c.want {
			t.Errorf("%s: got %d (%s), want %d", c.name, got, why, c.want)
		}
	}
}

func TestSortColumns(t *testing.T) {
	cases := []struct {
		sql  string
		want []int
		ok   bool
	}{
		{"select id, at from p order by at desc nulls last, p.id limit 5", []int{1, 0}, true},
		{"select id, at from p order by 2", []int{1}, true},
		{"select id, at from p order by at collate \"C\"", nil, false},
		{"select id, row_number() over (order by at) from p", nil, false},
	}
	for _, c := range cases {
		got, ok := readShape(c.sql).sortColumns([]string{"id", "at"})
		if ok != c.ok || len(got) != len(c.want) {
			t.Errorf("%s: got %v %v", c.sql, got, ok)
			continue
		}
		for i := range got {
			if got[i] != c.want[i] {
				t.Errorf("%s: got %v, want %v", c.sql, got, c.want)
			}
		}
	}
}

func TestSamePosition(t *testing.T) {
	cases := []struct {
		name string
		all  []position
		want bool
	}{
		{"same last change", []position{{applied: 9, heard: 5}, {applied: 9, heard: 12}}, true},
		{"quiet since the copies were made", []position{{heard: 12}, {heard: 12}}, true},
		{"one copy was made after the last change", []position{{applied: 9, heard: 12}, {heard: 12}}, true},
		{"one copy is behind", []position{{applied: 9, heard: 9}, {applied: 11, heard: 9}}, false},
		{"heard different amounts", []position{{heard: 9}, {heard: 12}}, false},
		{"nothing known", []position{{}, {}}, false},
	}
	for _, c := range cases {
		if got := samePosition(c.all...); got != c.want {
			t.Errorf("%s: got %v", c.name, got)
		}
	}
	if parsePosition("1/63E2AF0") != 1<<32|0x63E2AF0 || parsePosition("NULL") != 0 {
		t.Error("position read wrongly")
	}
}

func TestWithSortKeys(t *testing.T) {
	cases := []struct {
		sql, want string
		keys      []int
	}{
		{"select a from p order by lower(b) desc, 1 limit 5", "select a , lower(b) from p order by lower(b) desc, 1 limit 5", []int{-1, 0}},
		{"select extract(day from at) from p where x in (select y from z order by q) order by p.at nulls last, id",
			"select extract(day from at) , p.at, id from p where x in (select y from z order by q) order by p.at nulls last, id", []int{-2, -1}},
		{"with c as (select * from p) select a from c order by coalesce(b, 'x, y') for share",
			"with c as (select * from p) select a , coalesce(b, 'x, y') from c order by coalesce(b, 'x, y') for share", []int{-1}},
	}
	for _, c := range cases {
		got, keys, ok := withSortKeys(c.sql)
		// Spacing does not matter.
		if !ok || !slices.Equal(tokens(got), tokens(c.want)) || !slices.Equal(keys, c.keys) {
			t.Errorf("%s\n got %q %v %v", c.sql, got, keys, ok)
		}
	}
	for _, sql := range []string{
		"select distinct a from p order by a", "select a from p union select a from q order by 1",
		"select a from p", "select a from (select a from p order by b) x", "select 1 order by 1",
	} {
		if got, _, ok := withSortKeys(sql); ok {
			t.Errorf("%s was rewritten to %q", sql, got)
		}
	}
}

func TestSettleOrder(t *testing.T) {
	const sql = "select id from p order by at"
	f := []string{"id", "at"}
	j := &job{sql: sql, readableAs: func(sql string) []byte { return []byte(sql) }}
	settle := func(a, b *result) verdict {
		v, _ := settleOrder(readShape(sql), j, "", func([]byte) (*result, *result, bool) { return a, b, true })
		return v
	}
	if v := settle(answer(f, row("1", "mon"), row("2", "mon")), answer(f, row("2", "mon"), row("1", "mon"))); v != harmless {
		t.Errorf("tied rows gave %v", v)
	}
	if v := settle(answer(f, row("1", "mon"), row("2", "tue")), answer(f, row("2", "tue"), row("1", "mon"))); v != problem {
		t.Errorf("a changed order gave %v", v)
	}
	if v := settle(&result{errCode: "42703"}, &result{errCode: "42703"}); v != unsure {
		t.Errorf("a failed rewrite gave %v", v)
	}
}
