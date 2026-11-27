package cli

import (
	"errors"
	"flag"
	"fmt"
	"slices"
	"strings"

	"github.com/tanevanwifferen/Lightspeed/internal/gopls/protocol"
	"github.com/tanevanwifferen/Lightspeed/internal/render"
)

// --symbol: naming a position by what it is rather than by where it is.
//
// PLAN §4 calls this the ergonomic win agents actually need, and the
// reason is unflattering but real: an agent asked for a byte column
// guesses, and a guessed column silently answers about the wrong
// identifier. A dotted name is something the agent already knows.
//
// Resolution goes through workspace/symbol — the one LSP request that
// searches by name — and then converts the answer back into the
// ordinary `file:line:col` location syntax. That is deliberate: the
// symbol path is resolved to a location and the commands then run
// exactly as if the caller had typed that location, so there is one
// query path in this package and not two. It also means the location
// is reported in the warnings, so the caller can see which symbol was
// picked and paste it back.
//
// Ambiguity is never resolved by guessing. See chooseSymbol.

// symbolCandidateLimit bounds how many candidates an error message
// names. An agent needs enough to disambiguate, not a directory
// listing.
const symbolCandidateLimit = 10

// symbolFlags are the flags that let a location-shaped command take a
// symbol path instead of a location.
type symbolFlags struct {
	// query is --symbol, e.g. "pkg.Type.Method".
	query string
	// id is --id, a symbol id (docs/DECISIONS.md D21).
	id string
	// path is the directory whose workspace is searched. A symbol
	// path names no file, so unlike every other location there is
	// nothing in the argument itself to route on. For --id it is the
	// workspace the id's path is relative to.
	path string
}

func (f *symbolFlags) register(fs *flag.FlagSet) {
	fs.StringVar(&f.query, "symbol", "",
		"resolve a dotted symbol path (pkg.Type.Method) to a location, instead of naming one")
	fs.StringVar(&f.id, "id", "",
		"name the position by a symbol id (path::Container.Name#kind) from outline, symbols or workspace_symbol, instead of naming a location")
	fs.StringVar(&f.path, "path", ".",
		"directory whose workspace --symbol searches, and that --id's path is relative to")
}

// parseLocationFlags parses a command that names a position: either as
// a location argument or with --symbol.
//
// extra is the number of positional arguments that follow the
// location (1 for `rename <loc> <newname>`, 0 for the rest), so the
// accepted count is extra or extra+1 depending on which way the
// position was named. loc is the location argument as typed, empty
// when --symbol was used; rest is the remaining positional arguments.
func parseLocationFlags(e *env, c *command, args []string, extra int, register func(*flag.FlagSet)) (
	common *commonFlags, sf *symbolFlags, loc string, rest []string, err error) {
	sf = &symbolFlags{}
	common, positional, err := parseFlagsRange(e, c, args, extra, extra+1, func(fs *flag.FlagSet) {
		sf.register(fs)
		if register != nil {
			register(fs)
		}
	})
	if err != nil {
		return nil, nil, "", nil, err
	}

	if sf.query != "" && sf.id != "" {
		return nil, nil, "", nil, render.Errorf(render.CodeUsage,
			"%s: --symbol %q and --id %q both name a position; give one or the other", c.Name, sf.query, sf.id)
	}
	if sf.query == "" && sf.id == "" {
		if len(positional) != extra+1 {
			return nil, nil, "", nil, render.Errorf(render.CodeUsage,
				"%s: expected a location (%s), or --symbol or --id to name the position instead", c.Name, c.Args)
		}
		return common, sf, positional[0], positional[1:], nil
	}
	if len(positional) == extra+1 {
		flagName, value := "--symbol", sf.query
		if sf.id != "" {
			flagName, value = "--id", sf.id
		}
		return nil, nil, "", nil, render.Errorf(render.CodeUsage,
			"%s: %q and %s %q both name a position; give one or the other",
			c.Name, positional[0], flagName, value)
	}
	return common, sf, "", positional, nil
}

// location resolves however the caller named the position into the
// location syntax the rest of this package speaks. It returns the
// warnings the resolution produced — including which symbol was
// chosen, which is not a detail a caller should have to infer.
func (e *env) location(common *commonFlags, sf *symbolFlags, loc string) (string, []string, error) {
	switch {
	case sf != nil && sf.id != "":
		return resolveIDLocation(e, common, sf)
	case sf != nil && sf.query != "":
		return resolveSymbol(e, common, sf)
	}
	return loc, nil, nil
}

// resolveSymbol turns a dotted symbol path into a location.
//
// It runs in its own short-lived sessions: the symbol names no file, so
// every server that handles a file under --path is asked, at the same
// time (fanout.go), and the file the answer points at is then queried
// through the ordinary path. With the daemon's server pool these are
// lookups rather than server startups.
//
// The candidates of all servers are chosen among together, so a name
// that a Go type and a TypeScript class share is ambiguous, as it is
// to the caller.
func resolveSymbol(e *env, common *commonFlags, sf *symbolFlags) (string, []string, error) {
	segments, err := symbolSegments(sf.query)
	if err != nil {
		return "", nil, err
	}

	matches, warnings, err := e.resolveWorkspaceAll(sf.path, "", common.server)
	if err != nil {
		return "", nil, err
	}
	sessions, failures := openSessions(e, matches, common)
	defer closeSessions(sessions)

	// The query is the last segment only. workspace/symbol matches
	// names, not paths: servers differ on whether they do substring,
	// fuzzy or prefix matching, and every one of them can find a
	// symbol by its own name. The path is applied here instead, where
	// the rule is written down and testable.
	answers, failed := querySessions(e, common, sessions, methodWorkspaceSymbol,
		map[string]any{"query": segments[len(segments)-1]})
	failures = append(failures, failed...)

	var syms []sourcedSymbol
	for _, a := range answers {
		decoded, err := decodeWorkspaceSymbols(a.res.Result)
		if err != nil {
			return "", nil, err
		}
		for _, sym := range decoded {
			syms = append(syms, sourcedSymbol{symbol: sym, s: a.s})
		}
		warnings = append(warnings, a.res.Warnings...)
	}

	loc, chosen, err := chooseSymbol(sf.query, segments, syms)
	// A server that would have answered and did not outranks "no such
	// symbol": the symbol may be the one it knows. An ambiguity stands
	// either way — more candidates cannot make it less ambiguous.
	failWarnings, failErr := settleFailures(len(answers), err == nil || render.CodeForError(err) != render.CodeNotFound, failures)
	if failErr != nil {
		return "", nil, failErr
	}
	if err != nil && len(failWarnings) > 0 && render.CodeForError(err) == render.CodeNotFound {
		var coded *render.CodedError
		if errors.As(err, &coded) {
			withNote := *coded
			withNote.Message += "; " + strings.Join(failWarnings, "; ")
			err = &withNote
		}
	}
	return loc, slices.Concat(warnings, failWarnings, chosen), err
}

// A sourcedSymbol is a workspace/symbol candidate with the session that
// offered it, which is the one that can map its position.
type sourcedSymbol struct {
	symbol
	s *session
}

// symbolSegments splits a dotted symbol path, rejecting the shapes
// that cannot match anything.
func symbolSegments(query string) ([]string, error) {
	segments := strings.Split(query, ".")
	for _, seg := range segments {
		if strings.TrimSpace(seg) == "" {
			return nil, render.Errorf(render.CodeUsage,
				"--symbol %q is not a symbol path; write a dotted name such as pkg.Type.Method", query)
		}
	}
	return segments, nil
}

// chooseSymbol picks the one symbol a path names, or refuses.
//
// The matching rule, in full, because a caller has to be able to
// predict it:
//
//  1. A candidate's own dotted path is the server's containerName and
//     name joined with a dot — exactly what `workspace_symbol` prints.
//  2. The query matches when its segments are a suffix of that path,
//     compared segment by segment and case-sensitively. So
//     `Type.Method` matches `pkg.Type.Method`, and `Method` matches
//     both, and `Other.Method` matches neither.
//  3. If any candidate matches the query *exactly*, the inexact ones
//     are discarded. Otherwise `Server` would be ambiguous with
//     `Server.Server` in a package that has both.
//  4. Candidates that resolve to the same file and range are one
//     candidate. Servers do send duplicates, and duplicate-driven
//     ambiguity would be ambiguity we invented.
//
// Anything still ambiguous after that is an error naming every
// candidate as a location — never a silent first match. Picking one
// for the caller is how an agent renames the wrong Handle.
func chooseSymbol(query string, segments []string, syms []sourcedSymbol) (string, []string, error) {
	var (
		matches []sourcedSymbol
		exact   []sourcedSymbol
	)
	for _, sym := range syms {
		if !matchesSymbolPath(sym.symbol, segments) {
			continue
		}
		matches = append(matches, sym)
		if sym.Qualified == query {
			exact = append(exact, sym)
		}
	}
	if len(exact) > 0 {
		matches = exact
	}
	matches = dedupeSymbols(matches)

	switch len(matches) {
	case 0:
		return "", nil, noSuchSymbolError(query, syms)
	case 1:
	default:
		return "", nil, ambiguousSymbolError(query, matches)
	}

	sym := matches[0]
	s := sym.s
	if !sym.HasRange {
		return "", nil, render.Errorf(render.CodeNotFound,
			"--symbol %q: %s told us the symbol is in %s but not where; name a location instead",
			query, s.match.Server.Name, sym.URI)
	}
	where, err := symbolLocation(s, sym.symbol)
	if err != nil {
		return "", nil, err
	}
	return where, []string{fmt.Sprintf("--symbol %q resolved to %s", query, where)}, nil
}

// matchesSymbolPath reports whether the query segments are a
// segment-boundary suffix of the symbol's own dotted path. Comparing
// whole segments is what keeps `Handler` from matching `MyHandler`.
func matchesSymbolPath(sym symbol, segments []string) bool {
	have := strings.Split(sym.Qualified, ".")
	if len(segments) > len(have) {
		return false
	}
	return slices.Equal(have[len(have)-len(segments):], segments)
}

// dedupeSymbols collapses candidates that point at the same place.
func dedupeSymbols(syms []sourcedSymbol) []sourcedSymbol {
	type key struct {
		uri  protocol.DocumentURI
		rng  protocol.Range
		name string
	}
	seen := make(map[key]bool, len(syms))
	out := make([]sourcedSymbol, 0, len(syms))
	for _, sym := range syms {
		k := key{sym.URI, sym.Range, sym.Qualified}
		if seen[k] {
			continue
		}
		seen[k] = true
		out = append(out, sym)
	}
	return out
}

// symbolLocation renders a symbol as a location argument: a 1-based
// line and *byte* column, converted from the server's UTF-16 position
// through the vendored Mapper, so that feeding it back to lightspeed
// asks about the same identifier (PLAN §5.1).
func symbolLocation(s *session, sym symbol) (string, error) {
	m, err := s.docs.MapperForURI(sym.URI)
	if err != nil {
		return "", render.Errorf(render.CodeIOError,
			"--symbol: the symbol is in %s, which cannot be read: %v", sym.URI, err)
	}
	span, err := render.NewSpan(m, sym.Range)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("%s:%d:%d", span.Path, span.Start.Line, span.Start.Column), nil
}

// noSuchSymbolError reports a symbol path that matched nothing, and
// names what the server did offer for the same last segment — which is
// usually enough to see that the container prefix is wrong.
func noSuchSymbolError(query string, syms []sourcedSymbol) error {
	names := make([]string, 0, len(syms))
	for _, sym := range syms {
		if len(names) == symbolCandidateLimit {
			names = append(names, "…")
			break
		}
		names = append(names, sym.Qualified)
	}
	msg := fmt.Sprintf("--symbol %q matched no symbol", query)
	if len(names) > 0 {
		msg += "; the server offered: " + strings.Join(names, ", ")
	}
	return render.Errorf(render.CodeNotFound, "%s", msg).
		WithDetails(map[string]any{"symbol": query, "offered": names})
}

// ambiguousSymbolError refuses to choose between several matches.
//
// It is exit 2 rather than exit 1: the command did not fail to find
// anything, the invocation failed to identify one thing, and the fix
// is on the command line. Every candidate is reported as a location so
// that the retry is a copy-paste rather than a second search.
func ambiguousSymbolError(query string, matches []sourcedSymbol) error {
	type candidate struct {
		Symbol   string `json:"symbol"`
		Kind     string `json:"kind,omitempty"`
		Location string `json:"location"`
	}
	candidates := make([]candidate, 0, len(matches))
	described := make([]string, 0, len(matches))
	for _, sym := range matches {
		where, err := symbolLocation(sym.s, sym.symbol)
		if err != nil || !sym.HasRange {
			// Unreadable or position-less: still a candidate, and
			// hiding it would understate the ambiguity.
			where = string(sym.URI)
		}
		candidates = append(candidates, candidate{Symbol: sym.Qualified, Kind: sym.Kind, Location: where})
		if len(described) < symbolCandidateLimit {
			described = append(described, fmt.Sprintf("%s at %s", sym.Qualified, where))
		}
	}
	if len(matches) > len(described) {
		described = append(described, fmt.Sprintf("… and %d more", len(matches)-len(described)))
	}
	return render.Errorf(render.CodeUsage,
		"--symbol %q matches %d symbols; pass one of these locations instead: %s",
		query, len(matches), strings.Join(described, "; ")).
		WithDetails(map[string]any{"symbol": query, "candidates": candidates})
}
