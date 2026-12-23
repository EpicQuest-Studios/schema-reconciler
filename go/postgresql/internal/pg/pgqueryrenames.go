package pg

import (
	"regexp"
	"slices"
	"strings"
)

// queryNames is what the renames mean for the text of a query. Relations have
// their new names here.
type queryNames struct {
	// relation is the new name of a relation.
	relation func(old string) string
	// columns are the new names of a relation's columns, by their old ones.
	columns func(relation string) map[string]string
	// spelled is a name as the definition spells it.
	spelled func(name string) string
}

type queryToken struct {
	text       string
	start, end int
	// depth counts the parentheses around the token; a parenthesis counts as
	// outside.
	depth int
	// nested reports whether a query in parentheses holds the token.
	nested bool
	// outer reports whether the token is in the query itself or a part of its
	// UNION, not in a query within.
	outer bool
}

type querySource struct {
	relation string
	// own reports whether the relation is known by its own name rather than an
	// alias.
	own bool
}

type namedSource struct {
	name   string
	source querySource
}

var (
	queryTokens = regexp.MustCompile(`"(?:[^"]|"")*"|'(?:[^']|'')*'|\$\{namespace\}` +
		`|[\p{L}_][\p{L}\p{N}_$]*|[0-9][0-9A-Za-z_.]*|::|=>|\S`)
	nameStart = regexp.MustCompile(`^["\p{L}_]`)
	// afterSources are what can follow FROM and its relations.
	afterSources = []string{"", ";", "WHERE", "GROUP", "HAVING", "WINDOW", "UNION", "INTERSECT",
		"EXCEPT", "ORDER", "LIMIT", "OFFSET", "FETCH", "FOR"}
	// beforeOtherName precede a name that is not a column.
	beforeOtherName = []string{"AS", "::", "COLLATE", "OVER", "WINDOW"}
)

func tokenAt(ts []queryToken, i int) string {
	if i < 0 || i >= len(ts) {
		return ""
	}
	return ts[i].text
}

// renamedQuery is the text of a query with the names it has after the renames,
// and its former output columns. PostgreSQL stores a query by relation and
// column numbers and prints their current names. A selected column keeps the
// name it had: "SELECT v" becomes "SELECT w AS v". sources are the names that
// relations have besides those in FROM, only is the relation whose columns
// need no qualifier, and newOutputs are the names of the output columns when
// they change.
//
// It is not ok when the text is one this cannot tell for: a join USING a
// renamed column.
func renamedQuery(text string, names queryNames, sources []namedSource, only string,
	newOutputs []string) (renamed string, outputs []string, ok bool) {
	ts := tokenizeQuery(text)
	out := make([]string, len(ts))
	for i, t := range ts {
		out[i] = t.text
	}
	at := func(i int) string { return tokenAt(ts, i) }
	known := map[string]*querySource{}
	declare := func(name string, source querySource) {
		if other, found := known[name]; found && (other == nil || *other != source) {
			known[name] = nil
			return
		}
		known[name] = &source
	}
	for _, s := range sources {
		declare(s.name, s.source)
	}

	aliases := map[int]bool{}
	var selects []int
	var outer []int
	withNames := map[string]bool{}
	for i, t := range ts {
		if t.text == "SELECT" {
			selects = append(selects, i)
			if t.outer {
				outer = append(outer, i)
			}
		}
		if at(i+1) == "AS" && (at(i+2) == "(" || at(i+2) == "MATERIALIZED" || at(i+2) == "NOT") {
			withNames[unquotedName(t.text)] = true
		}
	}
	isSource := sourcePositions(ts)
	for i := range ts {
		qualified := at(i) == nsToken
		place := i
		if qualified {
			place = i + 2
		}
		if !isName(at(place)) || at(place+1) == "(" || !qualified &&
			(!isSource[i] || at(i+1) == "." || withNames[unquotedName(at(i))]) {
			continue
		}
		old := unquotedName(at(place))
		relation := names.relation(old)
		if relation != old {
			out[place] = names.spelled(relation)
		}
		aliases[place] = true
		if !isSource[i] {
			continue
		}
		next := place + 1
		if !isName(at(next)) {
			declare(old, querySource{relation, true})
		} else {
			aliases[next] = true
			if at(next+1) != "(" {
				declare(unquotedName(at(next)), querySource{relation, false})
			}
			next++
		}
		// the columns of a query's only relation are printed without a qualifier
		if len(outer) == 1 && !ts[i].nested && ts[i].depth == 0 && slices.Contains(afterSources, at(next)) &&
			(at(i-1) == "FROM" || at(i-1) == "ONLY" && at(i-2) == "FROM") {
			only = relation
		}
	}

	joined := map[string]bool{}
	for _, source := range known {
		if source != nil {
			for from, to := range names.columns(source.relation) {
				joined[from], joined[to] = true, true
			}
		}
	}
	for i := range ts {
		if at(i) == "USING" && at(i+1) == "(" {
			for j := i + 2; j < len(ts) && at(j) != ")"; j++ {
				if joined[unquotedName(at(j))] {
					return "", nil, false
				}
			}
		}
		if !isName(at(i)) || aliases[i] {
			continue
		}
		name := unquotedName(at(i))
		column := ""
		switch {
		case at(i-1) == ".":
			if isName(at(i-2)) && at(i-3) != "." && at(i+1) != "(" {
				if source := known[unquotedName(at(i-2))]; source != nil {
					column = names.columns(source.relation)[name]
				}
			}
		case at(i+1) == ".":
			if source := known[name]; source != nil && source.own && source.relation != name {
				column = source.relation
			}
		case only != "" && !ts[i].nested && at(i+1) != "(" && at(i+1) != "=>" &&
			!slices.Contains(beforeOtherName, at(i-1)):
			column = names.columns(only)[name]
		}
		if column != "" {
			out[i] = names.spelled(column)
		}
	}

	dropped := map[int]bool{}
	for _, selectAt := range selects {
		isOuter := ts[selectAt].outer
		for k, item := range selectedItems(ts, selectAt) {
			start, end := item[0], item[1]
			named := at(end-2) == "AS"
			last := end - 1 // of the expression
			if named {
				last = end - 3
			}
			plain := isName(at(last)) && (last == start ||
				last == start+2 && at(start+1) == "." && isName(at(start)))
			old := ""
			if named {
				old = unquotedName(at(end - 1))
			} else if plain {
				old = unquotedName(at(last))
			}
			if isOuter && selectAt == outer[0] {
				outputs = append(outputs, old)
			}
			if old == "" {
				continue // a whole row, or a name nobody can see
			}
			next := old
			if isOuter && k < len(newOutputs) {
				next = newOutputs[k]
			}
			switch {
			case plain && unquotedName(out[last]) == next:
				if named {
					dropped[end-2], dropped[end-1] = true, true
				}
			case named:
				out[end-1] = names.spelled(next)
			default:
				out[last] += " AS " + names.spelled(next)
			}
		}
	}

	var result strings.Builder
	end := 0
	for i, t := range ts {
		if !dropped[i] {
			result.WriteString(text[end:t.start] + out[i])
		}
		end = t.end
	}
	return result.String() + text[end:], outputs, true
}

// sourcePositions reports for each token whether a relation, function or query
// in FROM begins there.
func sourcePositions(ts []queryToken) []bool {
	is := make([]bool, len(ts))
	type group struct{ selects, from bool }
	groups := []group{{}}
	for i, t := range ts {
		before := tokenAt(ts, i-1)
		current := &groups[len(groups)-1]
		is[i] = before == "JOIN" || before == "FROM" && current.from || before == "," && current.from ||
			(before == "ONLY" || before == "LATERAL" || before == "(") && is[i-1]
		switch {
		case t.text == "(":
			groups = append(groups, group{})
		case t.text == ")":
			if len(groups) > 1 {
				groups = groups[:len(groups)-1]
			}
		case t.text == "SELECT":
			*current = group{selects: true}
		case t.text == "FROM":
			current.from = current.selects && before != "DISTINCT"
		case slices.Contains(afterSources, t.text):
			current.from = false
		}
	}
	return is
}

// listItems are the items of a comma-separated list.
func listItems(text string) []string {
	var items []string
	start := 0
	for _, t := range tokenizeQuery(text) {
		if t.text == "," && t.depth == 0 {
			items = append(items, strings.TrimSpace(text[start:t.start]))
			start = t.end
		}
	}
	return append(items, strings.TrimSpace(text[start:]))
}

// selectedItems are the items of a select list, each as its first token and
// the one after its last.
func selectedItems(ts []queryToken, selectAt int) [][2]int {
	depth := ts[selectAt].depth
	start := selectAt + 1
	if tokenAt(ts, start) == "DISTINCT" {
		start++
		if tokenAt(ts, start) == "ON" {
			start += 2
			for start < len(ts) && ts[start].depth > depth {
				start++
			}
			start++
		}
	}
	var items [][2]int
	i := start
	for ; i < len(ts) && ts[i].depth >= depth; i++ {
		if ts[i].depth > depth {
			continue
		}
		if ts[i].text == "FROM" {
			if ts[i-1].text != "DISTINCT" {
				break
			}
		} else if slices.Contains(afterSources, ts[i].text) {
			break
		}
		if ts[i].text == "," {
			items = append(items, [2]int{start, i})
			start = i + 1
		}
	}
	if i > start {
		items = append(items, [2]int{start, i})
	}
	return items
}

func tokenizeQuery(text string) []queryToken {
	found := queryTokens.FindAllStringIndex(text, -1)
	at := func(i int) string {
		if i < 0 || i >= len(found) {
			return ""
		}
		return text[found[i][0]:found[i][1]]
	}
	type level struct{ nested, outer bool }
	nesting := []level{{outer: true}}
	ts := make([]queryToken, len(found))
	for i, place := range found {
		token := at(i)
		if token == ")" && len(nesting) > 1 {
			nesting = nesting[:len(nesting)-1]
		}
		current := nesting[len(nesting)-1]
		ts[i] = queryToken{token, place[0], place[1], len(nesting) - 1, current.nested, current.outer}
		if token == "(" {
			before, next := at(i-1), at(i+1)
			if before == "ALL" {
				before = at(i - 2)
			}
			nesting = append(nesting, level{
				nested: current.nested || slices.Contains([]string{"SELECT", "WITH", "VALUES"}, next),
				outer: current.outer && slices.Contains([]string{"", "(", "UNION", "INTERSECT", "EXCEPT"}, before) &&
					(next == "(" || next == "SELECT"),
			})
		}
	}
	return ts
}

// isName reports a quoted or lower-case word: PostgreSQL prints its keywords
// in capitals.
func isName(token string) bool {
	return nameStart.MatchString(token) && (token[0] < 'A' || token[0] > 'Z')
}
