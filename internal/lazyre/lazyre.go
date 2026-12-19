// Package lazyre is a regular expression compiled on first use. Package-level patterns with
// bounded repeats such as {0,127} compile into large programs; compiling them all at start-up
// cost every `rsap` invocation milliseconds that P16-R11 (start in < 20 ms) cannot spare.
package lazyre

import (
	"regexp"
	"sync"
)

// Regexp is a pattern that compiles on its first use and is safe for concurrent use.
type Regexp struct {
	pattern string
	once    sync.Once
	re      *regexp.Regexp
}

var (
	mu  sync.Mutex
	all []*Regexp
)

// New records a pattern; it compiles on first use and panics then if it is invalid, as
// regexp.MustCompile would at start-up. CompileAll, called from a test, finds a bad one early.
func New(pattern string) *Regexp {
	r := &Regexp{pattern: pattern}
	mu.Lock()
	all = append(all, r)
	mu.Unlock()
	return r
}

// Re is the compiled expression.
func (r *Regexp) Re() *regexp.Regexp {
	r.once.Do(func() { r.re = regexp.MustCompile(r.pattern) })
	return r.re
}

func (r *Regexp) String() string                           { return r.pattern }
func (r *Regexp) MatchString(s string) bool                { return r.Re().MatchString(s) }
func (r *Regexp) FindString(s string) string               { return r.Re().FindString(s) }
func (r *Regexp) FindStringSubmatch(s string) []string     { return r.Re().FindStringSubmatch(s) }
func (r *Regexp) ReplaceAllString(src, repl string) string { return r.Re().ReplaceAllString(src, repl) }
func (r *Regexp) FindAllStringSubmatch(s string, n int) [][]string {
	return r.Re().FindAllStringSubmatch(s, n)
}

// CompileAll compiles every pattern recorded so far and returns the first that does not compile.
func CompileAll() error {
	mu.Lock()
	list := append([]*Regexp(nil), all...)
	mu.Unlock()
	for _, r := range list {
		if _, err := regexp.Compile(r.pattern); err != nil {
			return err
		}
	}
	return nil
}
