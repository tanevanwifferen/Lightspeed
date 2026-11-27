package cli

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sync"

	"github.com/tanevanwifferen/Lightspeed/internal/client"
	"github.com/tanevanwifferen/Lightspeed/internal/render"
	"github.com/tanevanwifferen/Lightspeed/internal/router"
)

// Workspace-wide commands on a workspace with several servers.
//
// A command that names a file is routed by that file. A command that names
// only a directory — workspace_symbol, --symbol, `daemon start` — has no file
// to route by, and a repository with a Go backend and a TypeScript frontend
// has no single server that can speak for it. Such a command asks every
// (server, workspace root) pair found under the directory, at the same time,
// and merges the answers.
//
// The rule for a partial answer is the rule of PLAN §5.2 applied to several
// servers: an empty result is only reported when every server that could have
// filled it was asked. See settleFailures.

// maxWorkspaceTargets bounds how many servers one directory-scoped command
// will start. A repository with forty Go modules would otherwise start forty
// gopls processes for one name search; past the bound the command says which
// roots it left out.
const maxWorkspaceTargets = 16

// resolveWorkspaceAll finds every server session a directory-scoped command
// has to ask: one [router.Match] per distinct (server, workspace root) among
// the files under dir, in the order the lexical walk first meets them.
//
// An explicit --language, or a dir that is in fact a file, names one target
// and is resolved as everywhere else. --server keeps only the roots that
// server handles. The walk is anchorFile's: the same skip list and the same
// bound.
//
// Files that have no root marker fall back to their own directory as the
// root, and a tree of loose scripts would be one server per directory; only
// the first such root is kept for each server, and the warning says how many
// were not.
func (e *env) resolveWorkspaceAll(dir, languageID, serverName string) ([]router.Match, []string, error) {
	abs, err := filepath.Abs(dir)
	if err != nil {
		return nil, nil, render.Errorf(render.CodeUsage, "resolving %s: %v", dir, err)
	}
	info, err := os.Stat(abs)
	if err != nil {
		return nil, nil, render.Errorf(render.CodeNoSuchFile, "%s: no such file or directory", dir)
	}
	if !info.IsDir() || languageID != "" {
		m, err := e.resolveTarget(abs, languageID, serverName)
		if err != nil {
			return nil, nil, err
		}
		return []router.Match{m}, nil, nil
	}
	cfg, err := e.workspaceConfig(abs)
	if err != nil {
		return nil, nil, err
	}

	type targetKey struct{ server, root string }
	// Files of one language in one directory resolve alike, so the walk up
	// the tree for root markers is paid once per (directory, language) and
	// not once per file.
	type memoKey struct{ dir, language string }
	var (
		matches   []router.Match
		seen      = map[targetKey]bool{}
		memo      = map[memoKey]*router.Match{}
		fallbacks = map[string]bool{}
		loose     = map[string]int{}
		anyClaim  bool
		scanned   int
	)
	pick := func(path string) *router.Match {
		found, err := cfg.router.Resolve(path)
		if err != nil {
			return nil
		}
		anyClaim = true
		if serverName == "" {
			return &found[0]
		}
		for i := range found {
			if found[i].Server.Name == serverName {
				return &found[i]
			}
		}
		return nil
	}
	_ = filepath.WalkDir(abs, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return nil // an unreadable subtree is not a reason to fail the search
		}
		if scanned++; scanned > anchorScanLimit {
			return filepath.SkipAll
		}
		if d.IsDir() {
			if path != abs && skipDir(d.Name()) {
				return filepath.SkipDir
			}
			return nil
		}
		var m *router.Match
		if lang := router.LanguageID(path); lang != "" {
			k := memoKey{filepath.Dir(path), lang}
			cached, ok := memo[k]
			if !ok {
				cached = pick(path)
				memo[k] = cached
			}
			m = cached
		} else {
			m = pick(path)
		}
		if m == nil {
			return nil
		}
		k := targetKey{m.Server.Name, m.Root}
		if seen[k] {
			return nil
		}
		seen[k] = true
		if m.Fallback() {
			if fallbacks[m.Server.Name] {
				loose[m.Server.Name]++
				return nil
			}
			fallbacks[m.Server.Name] = true
		}
		matches = append(matches, *m)
		return nil
	})

	if len(matches) == 0 {
		if serverName != "" && anyClaim {
			return nil, nil, render.Errorf(render.CodeNoServer,
				"no server named %q handles any file under %s", serverName, abs).
				WithDetails(map[string]any{"path": abs, "server": serverName})
		}
		return nil, nil, render.Errorf(render.CodeNoServer,
			"no server handles any file under %s; name its language with --language", abs).
			WithDetails(map[string]any{"path": abs})
	}

	var warnings []string
	for _, name := range sortedKeys(loose) {
		warnings = append(warnings, fmt.Sprintf(
			"%s: %d more director(ies) of files with no root marker were not searched; name one with --path",
			name, loose[name]))
	}
	if len(matches) > maxWorkspaceTargets {
		warnings = append(warnings, fmt.Sprintf(
			"%d workspace roots were found under %s and only the first %d were searched; narrow the search with --path",
			len(matches), abs, maxWorkspaceTargets))
		matches = matches[:maxWorkspaceTargets]
	}
	return matches, warnings, nil
}

// A targetFailure is one server of a fan-out that could not be asked, or did
// not answer.
type targetFailure struct {
	match router.Match
	err   error
}

func (f targetFailure) String() string {
	return fmt.Sprintf("%s at %s: %s", f.match.Server.Name, f.match.Root, oneLine(f.err.Error()))
}

// openSessions starts (or finds warm) the server of every match, at the same
// time. The sessions come back in the order of matches; the caller closes
// them with closeSessions. A server that could not be started is a failure
// and not an error, so that one uninstalled server does not hide the others.
func openSessions(e *env, matches []router.Match, common *commonFlags) ([]*session, []targetFailure) {
	sessions := make([]*session, len(matches))
	errs := make([]error, len(matches))
	var wg sync.WaitGroup
	for i, m := range matches {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ctx, cancel := context.WithTimeout(e.base(), common.timeout)
			defer cancel()
			sessions[i], errs[i] = startSession(ctx, e, m, common.gateOptions())
		}()
	}
	wg.Wait()

	var (
		open   []*session
		failed []targetFailure
	)
	for i, s := range sessions {
		if errs[i] != nil {
			failed = append(failed, targetFailure{match: matches[i], err: errs[i]})
			continue
		}
		open = append(open, s)
	}
	return open, failed
}

func closeSessions(sessions []*session) {
	for _, s := range sessions {
		s.close()
	}
}

// A sessionAnswer is one server's answer to a fanned-out query.
type sessionAnswer struct {
	s   *session
	res client.QueryResult
}

// querySessions sends one gated request to every session at the same time.
// Answers and failures keep the order of sessions.
func querySessions(e *env, common *commonFlags, sessions []*session, method string, params any) ([]sessionAnswer, []targetFailure) {
	results := make([]client.QueryResult, len(sessions))
	errs := make([]error, len(sessions))
	var wg sync.WaitGroup
	for i, s := range sessions {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ctx, cancel := context.WithTimeout(e.base(), common.timeout+gateSlack)
			defer cancel()
			results[i], errs[i] = s.query(ctx, method, params)
		}()
	}
	wg.Wait()

	var (
		answers []sessionAnswer
		failed  []targetFailure
	)
	for i, s := range sessions {
		if errs[i] != nil {
			failed = append(failed, targetFailure{match: s.match, err: errs[i]})
			continue
		}
		answers = append(answers, sessionAnswer{s: s, res: results[i]})
	}
	return answers, failed
}

// standingGap reports whether a failure is a fact about the setup and not
// about this moment: the server is not installed, or cannot answer this
// method at all. Asking again will not change it, and the fix is not on the
// command line, so it never turns an answer into an error — it is warned
// about. Everything else (still indexing, timed out, crashed) is a server
// that would have answered, and whose silence must not read as "nothing".
func standingGap(err error) bool {
	switch render.CodeForError(err) {
	case render.CodeServerNotInstalled, render.CodeUnsupportedMethod, render.CodeOffline, render.CodeMiseUnavailable:
		return true
	}
	return false
}

// settleFailures decides what the failures of a fan-out mean for its answer.
//
//   - No server answered: the first failure is the command's error, exactly
//     as it would have been with one server.
//   - Some answered and something was found (found is true): the answer
//     stands, and each failure is a warning naming the server not searched.
//   - Some answered and nothing was found: a server that would have answered
//     (not ready, timed out, crashed) is the command's error, because an empty
//     answer that it might have filled cannot be vouched for (PLAN §5.2). A
//     server that is not installed or lacks the method is still a warning.
func settleFailures(answered int, found bool, failures []targetFailure) ([]string, error) {
	if len(failures) == 0 {
		return nil, nil
	}
	if answered == 0 {
		return nil, failures[0].err
	}
	if !found {
		for _, f := range failures {
			if !standingGap(f.err) {
				return nil, f.err
			}
		}
	}
	warnings := make([]string, len(failures))
	for i, f := range failures {
		warnings[i] = "not searched — " + f.String()
	}
	return warnings, nil
}
