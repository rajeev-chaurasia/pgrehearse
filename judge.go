package main

import "slices"

type verdict int

const (
	same verdict = iota
	harmless
	problem
	unsure
)

// agrees reports whether two answers match as far as the query promises. With
// no ORDER BY the order of rows is not part of the answer.
func agrees(q queryShape, a, b *result) (ok, reordered bool) {
	if a.errCode != b.errCode {
		return false, false
	}
	if a.errCode != "" {
		return true, false
	}
	if slices.Equal(a.rows, b.rows) {
		return true, false
	}
	if len(q.orderBy) == 0 && len(a.rows) == len(b.rows) {
		onlyA, onlyB := difference(a.rows, b.rows)
		if len(onlyA)+len(onlyB) == 0 {
			return true, true
		}
	}
	return false, false
}

func difference(a, b []string) (onlyA, onlyB []string) {
	count := map[string]int{}
	for _, row := range a {
		count[row]++
	}
	for _, row := range b {
		if count[row] > 0 {
			count[row]--
		} else {
			onlyB = append(onlyB, row)
		}
	}
	for _, row := range a {
		if count[row] > 0 {
			count[row]--
			onlyA = append(onlyA, row)
		}
	}
	return
}

// judge explains a difference that was seen when both copies held the same
// data. old is the unchanged copy.
func judge(q queryShape, old, changed *result) (verdict, string) {
	if ok, reordered := agrees(q, old, changed); ok {
		if reordered {
			return harmless, "rows in another order, none was asked for"
		}
		return same, ""
	}
	if old.errCode != changed.errCode {
		if changed.errCode != "" {
			return problem, "error: " + changed.errText
		}
		return problem, "error only on the unchanged copy: " + old.errText
	}

	onlyOld, onlyNew := difference(old.rows, changed.rows)
	keys, known := q.sortColumns(old.fields)

	if len(onlyOld)+len(onlyNew) == 0 {
		if !known {
			return unsure, "order changed, sort column not returned"
		}
		if slices.Equal(sortKeys(old.rows, keys), sortKeys(changed.rows, keys)) {
			return harmless, "tied rows in another order"
		}
		return problem, "sort order changed"
	}
	if q.unorderedLimit {
		return harmless, "stops early with no order given"
	}
	if q.limited || q.skips {
		if known && onlyTiesDiffer(q, old.rows, changed.rows, onlyOld, onlyNew, keys) {
			return harmless, "tied rows at the cut"
		}
		if !known && slices.Equal(old.fields, changed.fields) && len(onlyOld) == len(onlyNew) {
			return unsure, "different rows at a cut, sort column not returned"
		}
	}
	switch {
	case len(onlyNew) == 0:
		return problem, "rows missing"
	case len(onlyOld) == 0:
		return problem, "extra rows"
	}
	return problem, "different values"
}

func sortKeys(rows []string, keys []int) []string {
	out := make([]string, len(rows))
	for i, row := range rows {
		cols := values([]byte(row))
		for _, k := range keys {
			if k < len(cols) {
				out[i] += cols[k] + "\x00"
			}
		}
	}
	return out
}

// onlyTiesDiffer is true when both answers have the same sort keys in the same
// order and every row that differs is tied with a row at the edge of the page.
func onlyTiesDiffer(q queryShape, old, changed, onlyOld, onlyNew []string, keys []int) bool {
	a, b := sortKeys(old, keys), sortKeys(changed, keys)
	if len(a) == 0 || !slices.Equal(a, b) {
		return false
	}
	for _, key := range sortKeys(append(onlyOld, onlyNew...), keys) {
		atEnd := q.limited && key == a[len(a)-1]
		atStart := q.skips && key == a[0]
		if !atEnd && !atStart {
			return false
		}
	}
	return true
}
