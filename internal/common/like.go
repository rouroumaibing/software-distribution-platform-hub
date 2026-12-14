package common

import "strings"

// EscapeLike escapes SQL LIKE wildcards in a user-supplied pattern so the
// value matches literally inside a LIKE / ILIKE clause. Without escaping, a
// `%` or `_` in the input widens the match beyond the intended semantics
// (e.g. a name filter of "%" matching every row). Escaping the backslash
// first keeps the escape character itself literal.
func EscapeLike(s string) string {
	return strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`).Replace(s)
}
