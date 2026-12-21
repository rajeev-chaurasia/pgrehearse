package main

import (
	"math"
	"slices"
	"strconv"
	"strings"
)

// queryShape is the little the checker needs to know about a query: whether
// it promises an order, and whether it can stop early without one.
type queryShape struct {
	orderBy        []string
	limited        bool
	skips          bool
	unorderedLimit bool
	// keys says where the sort columns are, when the query was rewritten to
	// return them.
	keys []int
}

// shapeKey is the query with its literal values taken out, so the same query
// written with other values, or with a list of another length, counts as one.
func shapeKey(sql string) string {
	var out []string
	for _, w := range tokens(sql) {
		if w == "'string'" || w[0] >= '0' && w[0] <= '9' {
			w = "?"
		}
		if n := len(out); w == "?" && n >= 2 && out[n-1] == "," && out[n-2] == "?" {
			out = out[:n-1]
			continue
		}
		out = append(out, w)
	}
	return strings.Join(out, " ")
}

type scope struct{ ordered, limited bool }

func readShape(sql string) queryShape {
	var (
		q      queryShape
		scopes = []scope{{}}
		item   []string
		inSort bool
	)
	endItem := func() {
		if inSort && len(item) > 0 {
			q.orderBy = append(q.orderBy, strings.Join(item, " "))
		}
		item = nil
	}
	leave := func() {
		last := scopes[len(scopes)-1]
		if last.limited && !last.ordered {
			q.unorderedLimit = true
		}
	}
	words := tokens(sql)
	for i, w := range words {
		top := len(scopes) == 1
		here := &scopes[len(scopes)-1]
		switch {
		case w == "(":
			scopes = append(scopes, scope{})
		case w == ")":
			if !top {
				leave()
				scopes = scopes[:len(scopes)-1]
			}
		case w == "order" && i+1 < len(words) && words[i+1] == "by":
			here.ordered = true
			if top {
				inSort = true
				continue
			}
		case w == "limit" || w == "fetch":
			here.limited = true
			if top {
				endItem()
				inSort, q.limited = false, true
			}
		case w == "offset":
			if top {
				endItem()
				inSort, q.skips = false, true
			}
		case w == "for" || w == ";":
			if top {
				endItem()
				inSort = false
			}
		case w == "," && top:
			endItem()
			continue
		}
		if inSort && !(w == "by" && len(item) == 0) {
			item = append(item, w)
		}
	}
	endItem()
	leave()
	return q
}

// sortColumns finds which returned columns the query is sorted by. It gives up
// when any key is not a plain returned column.
func (q queryShape) sortColumns(fields []string) ([]int, bool) {
	var out []int
	for _, k := range q.keys {
		if k < 0 {
			k += len(fields)
		}
		out = append(out, k)
	}
	if out != nil {
		return out, true
	}
	for _, item := range q.orderBy {
		words := strings.Fields(item)
		for len(words) > 1 {
			last := words[len(words)-1]
			if last != "asc" && last != "desc" && last != "nulls" && last != "first" && last != "last" {
				break
			}
			words = words[:len(words)-1]
		}
		if n, err := strconv.Atoi(words[0]); err == nil && len(words) == 1 && n >= 1 && n <= len(fields) {
			out = append(out, n-1)
			continue
		}
		if len(words) == 3 && words[1] == "." {
			words = words[2:]
		}
		found := -1
		for i, f := range fields {
			if len(words) == 1 && f == words[0] {
				if found >= 0 {
					return nil, false
				}
				found = i
			}
		}
		if found < 0 {
			return nil, false
		}
		out = append(out, found)
	}
	return out, len(out) > 0
}

type token struct {
	word       string
	start, end int
}

func tokens(sql string) []string {
	var out []string
	for _, t := range scan(sql) {
		out = append(out, t.word)
	}
	return out
}

// scan splits a query into lower case words and single symbols. Strings are
// kept as one token and comments are dropped, so neither can look like syntax.
func scan(sql string) []token {
	var out []token
	for i := 0; i < len(sql); {
		c, start, word := sql[i], i, ""
		switch {
		case c == ' ' || c == '\n' || c == '\t' || c == '\r':
			i++
		case strings.HasPrefix(sql[i:], "--"):
			i = until(sql, i, "\n")
		case strings.HasPrefix(sql[i:], "/*"):
			i = until(sql, i+2, "*/")
		case c == '\'':
			i, word = until(sql, i+1, "'"), "'string'"
		case c == '"':
			i = until(sql, i+1, `"`)
			word = strings.TrimSuffix(sql[start+1:i], `"`)
		case c == '$' && dollarTag(sql[i:]) != "":
			tag := dollarTag(sql[i:])
			i, word = until(sql, i+len(tag), tag), "'string'"
		case isWord(c):
			for i < len(sql) && isWord(sql[i]) {
				i++
			}
			word = strings.ToLower(sql[start:i])
		default:
			i++
			word = string(c)
		}
		if word != "" {
			out = append(out, token{word, start, i})
		}
	}
	return out
}

// withSortKeys rewrites a query to also return what it sorts by. The keys say
// where to find each value: from the start, or from the end when negative.
func withSortKeys(sql string) (rewritten string, keys []int, ok bool) {
	depth, from, by, end := 0, -1, -1, len(sql)
	var cuts []int
	words := scan(sql)
	for i, t := range words {
		switch t.word {
		case "(", "[":
			depth++
		case ")", "]":
			depth--
		}
		if depth > 0 {
			continue
		}
		switch t.word {
		case "distinct", "union", "intersect", "except", "using":
			return "", nil, false
		case "from":
			if from < 0 {
				from = t.start
			}
		case "by":
			if i > 0 && words[i-1].word == "order" {
				by = t.end
			}
		case ",":
			if by >= 0 {
				cuts = append(cuts, t.start)
			}
		case "limit", "offset", "fetch", "for", ";":
			if by >= 0 && end == len(sql) {
				end = t.start
			}
		}
	}
	if from < 0 || by < from {
		return "", nil, false
	}
	var added []string
	start := by
	for _, cut := range append(cuts, end) {
		if cut > end {
			break
		}
		item := scan(sql[start:cut])
		for len(item) > 1 && slices.Contains([]string{"asc", "desc", "nulls", "first", "last"}, item[len(item)-1].word) {
			item = item[:len(item)-1]
		}
		if len(item) == 0 {
			return "", nil, false
		}
		if n, err := strconv.Atoi(item[0].word); err == nil && len(item) == 1 {
			keys = append(keys, n-1)
		} else {
			added = append(added, sql[start:cut][item[0].start:item[len(item)-1].end])
			keys = append(keys, math.MinInt)
		}
		start = cut + 1
	}
	next := -len(added)
	for i := range keys {
		if keys[i] == math.MinInt {
			keys[i] = next
			next++
		}
	}
	if len(added) == 0 {
		return sql, keys, true
	}
	return sql[:from] + ", " + strings.Join(added, ", ") + " " + sql[from:], keys, true
}

func until(sql string, from int, end string) int {
	if at := strings.Index(sql[from:], end); at >= 0 {
		return from + at + len(end)
	}
	return len(sql)
}

func dollarTag(s string) string {
	for i := 1; i < len(s); i++ {
		if s[i] == '$' {
			return s[:i+1]
		}
		if !isWord(s[i]) || (i == 1 && s[i] >= '0' && s[i] <= '9') {
			return ""
		}
	}
	return ""
}

func isWord(c byte) bool {
	return c == '_' || c >= '0' && c <= '9' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= 0x80
}
