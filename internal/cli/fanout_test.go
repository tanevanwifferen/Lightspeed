package cli

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// A repository with a Go backend and a TypeScript frontend: two servers, two
// workspace roots, one workspace. The directory-scoped commands have to ask
// both (fanout.go).

// polyglotServer is how one of the two servers of the fixture behaves.
type polyglotServer struct {
	// results is the scripted server's canned answers.
	results map[string]any
	// indexing makes it report work that never finishes.
	indexing bool
	// missing makes its executable one that does not exist.
	missing bool
}

// polyglotRepo writes the fixture and points gopls and vtsls at two scripted
// servers that answer differently, which the shared environment of
// scenario.apply cannot do: each gets a launcher that sets its own script.
// build is given the two source files, so that canned answers can name them.
func polyglotRepo(t *testing.T, build func(goFile, tsFile string) (gopls, vtsls polyglotServer)) (root, goFile, tsFile string) {
	t.Helper()
	root = t.TempDir()
	for _, dir := range []string{".git", "backend", "frontend"} {
		if err := os.Mkdir(filepath.Join(root, dir), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	write(t, filepath.Join(root, "backend", "go.mod"), "module backend\n\ngo 1.27\n")
	goFile = filepath.Join(root, "backend", "main.go")
	write(t, goFile, "package main\n\nfunc Handler() {}\n")
	write(t, filepath.Join(root, "frontend", "package.json"), "{}\n")
	tsFile = filepath.Join(root, "frontend", "app.ts")
	write(t, tsFile, "export class App {}\n\nexport function Handler() {}\n")

	scenario{ownServers: true}.apply(t)
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	config := useConfigDir(t)
	bin := t.TempDir()
	gopls, vtsls := build(goFile, tsFile)
	for name, server := range map[string]polyglotServer{"gopls": gopls, "vtsls": vtsls} {
		if server.missing {
			writeUserServer(t, config, name+".toml", commandOverride(name, "lightspeed-definitely-not-installed"))
			continue
		}
		mode := scenarioScript
		if server.indexing {
			mode = scenarioIndexing
		}
		results := server.results
		if results == nil {
			results = map[string]any{}
		}
		launcher := shellScript(t, bin, name+"-fake", fmt.Sprintf(
			"%s='%s'\n%s=%s\nexport %s %s\nexec %s \"$@\"\n",
			resultsEnv, mustJSON(t, results), scenarioEnv, mode, resultsEnv, scenarioEnv, strconv.Quote(exe)))
		writeUserServer(t, config, name+".toml", commandOverride(name, launcher))
	}
	return root, goFile, tsFile
}

func symbolsOf(syms ...any) map[string]any {
	return map[string]any{methodWorkspaceSymbol: syms}
}

// TestWorkspaceSymbolAsksEveryServer: one search answers for the backend and
// the frontend, each from its own server, with paths relative to the root
// they have in common.
func TestWorkspaceSymbolAsksEveryServer(t *testing.T) {
	root, _, _ := polyglotRepo(t, func(goFile, tsFile string) (polyglotServer, polyglotServer) {
		return polyglotServer{results: symbolsOf(wsSymbol("Handler", "main", 12, goFile, 2, 5, 12))},
			polyglotServer{results: symbolsOf(wsSymbol("App", "", 5, tsFile, 0, 13, 16))}
	})

	code, stdout, stderr := runMain("workspace_symbol", "a", "--path", root)
	if code != ExitOK {
		t.Fatalf("exit code = %d, want %d; stdout: %s stderr: %s", code, ExitOK, stdout, stderr)
	}
	got := decodeResults(t, stdout)
	paths := map[string]string{}
	for _, r := range got.Results {
		paths[r.Label] = r.Path
	}
	want := map[string]string{"main.Handler": "backend/main.go", "App": "frontend/app.ts"}
	for label, path := range want {
		if paths[label] != path {
			t.Errorf("%s is at %q, want %q (%s)", label, paths[label], path, stdout)
		}
	}
	if got.Count != 2 {
		t.Errorf("count = %d, want 2 (%s)", got.Count, stdout)
	}
}

// TestSymbolFlagFindsTheOtherLanguage: --symbol names no file, so the symbol
// may belong to either server; before the fan-out only the first language in
// the tree was searched.
func TestSymbolFlagFindsTheOtherLanguage(t *testing.T) {
	root, _, _ := polyglotRepo(t, func(goFile, tsFile string) (polyglotServer, polyglotServer) {
		return polyglotServer{results: symbolsOf()},
			polyglotServer{results: map[string]any{
				methodWorkspaceSymbol: []any{wsSymbol("App", "", 5, tsFile, 0, 13, 16)},
				methodReferences:      []any{loc(tsFile, 0, 13, 16)},
			}}
	})

	code, stdout, stderr := runMain("references", "--symbol", "App", "--path", root)
	if code != ExitOK {
		t.Fatalf("exit code = %d, want %d; stdout: %s stderr: %s", code, ExitOK, stdout, stderr)
	}
	env := decodeEnvelope(t, stdout)
	if !hasWarning(env.Warnings, "app.ts:1:14") {
		t.Errorf("warnings = %q, want the frontend location the symbol resolved to", env.Warnings)
	}
}

// TestSymbolFlagIsAmbiguousAcrossServers: a name both languages declare is two
// candidates, and choosing one for the caller is what D11 forbids.
func TestSymbolFlagIsAmbiguousAcrossServers(t *testing.T) {
	root, _, _ := polyglotRepo(t, func(goFile, tsFile string) (polyglotServer, polyglotServer) {
		return polyglotServer{results: symbolsOf(wsSymbol("Handler", "", 12, goFile, 2, 5, 12))},
			polyglotServer{results: symbolsOf(wsSymbol("Handler", "", 12, tsFile, 2, 16, 23))}
	})

	code, stdout, _ := runMain("references", "--symbol", "Handler", "--path", root)
	if code != ExitUsage {
		t.Fatalf("exit code = %d, want %d; stdout: %s", code, ExitUsage, stdout)
	}
	env := decodeEnvelope(t, stdout)
	if env.Error == nil || !strings.Contains(env.Error.Message, "main.go") || !strings.Contains(env.Error.Message, "app.ts") {
		t.Fatalf("error = %+v, want both candidates named", env.Error)
	}
}

// TestFanOutWithAServerNotInstalled: a missing server does not hide the one
// that is there, and is named in a warning — also when nothing was found,
// because installing it is not something asking again will do.
func TestFanOutWithAServerNotInstalled(t *testing.T) {
	root, _, _ := polyglotRepo(t, func(goFile, tsFile string) (polyglotServer, polyglotServer) {
		return polyglotServer{results: symbolsOf(wsSymbol("Handler", "main", 12, goFile, 2, 5, 12))},
			polyglotServer{missing: true}
	})
	t.Setenv("PATH", t.TempDir()) // nothing to find, and no mise to ask

	code, stdout, stderr := runMain("workspace_symbol", "Handler", "--path", root)
	if code != ExitOK {
		t.Fatalf("exit code = %d, want %d; stdout: %s stderr: %s", code, ExitOK, stdout, stderr)
	}
	env := decodeEnvelope(t, stdout)
	if got := decodeResults(t, stdout); got.Count != 1 {
		t.Errorf("count = %d, want the backend's one symbol (%s)", got.Count, stdout)
	}
	if !hasWarning(env.Warnings, "not searched — vtsls") {
		t.Errorf("warnings = %q, want one naming the server that was not searched", env.Warnings)
	}

	code, stdout, _ = runMain("references", "--symbol", "Missing", "--path", root)
	env = decodeEnvelope(t, stdout)
	if env.Error == nil || env.Error.Code != "not_found" || !strings.Contains(env.Error.Message, "not searched — vtsls") {
		t.Fatalf("exit %d, error = %+v, want not_found naming the server that was not searched", code, env.Error)
	}
}

// TestFanOutNeverVouchesForAnEmptyAnswer: a server that is still indexing
// might know the symbol the other does not, so "nothing found" is not_ready
// (PLAN §5.2) — while something found by the other is still reported.
func TestFanOutNeverVouchesForAnEmptyAnswer(t *testing.T) {
	root, _, _ := polyglotRepo(t, func(goFile, tsFile string) (polyglotServer, polyglotServer) {
		return polyglotServer{results: symbolsOf()}, polyglotServer{indexing: true}
	})

	code, stdout, _ := runMain("workspace_symbol", "App", "--path", root, "--timeout", "300ms")
	if code != ExitNotReady {
		t.Fatalf("exit code = %d, want %d; stdout: %s", code, ExitNotReady, stdout)
	}
	code, stdout, _ = runMain("references", "--symbol", "App", "--path", root, "--timeout", "300ms")
	if code != ExitNotReady {
		t.Fatalf("--symbol: exit code = %d, want %d; stdout: %s", code, ExitNotReady, stdout)
	}
}

// TestDaemonStartStartsEveryServer: one command, one language-server process
// per (server, root), all held by the workspace's daemon afterwards.
func TestDaemonStartStartsEveryServer(t *testing.T) {
	root, _, _ := polyglotRepo(t, func(string, string) (polyglotServer, polyglotServer) {
		return polyglotServer{}, polyglotServer{}
	})
	daemonEnv(t, "1m")
	spawns, _ := spawnLog(t)

	code, stdout, stderr := runMain("daemon", "start", "--path", filepath.Join(root, "backend"))
	if code != ExitOK {
		t.Fatalf("exit code = %d, want %d; stdout: %s stderr: %s", code, ExitOK, stdout, stderr)
	}
	env := decodeEnvelope(t, stdout)
	raw, err := json.Marshal(env.Data)
	if err != nil {
		t.Fatal(err)
	}
	var data daemonStartData
	if err := json.Unmarshal(raw, &data); err != nil {
		t.Fatal(err)
	}
	held := map[string]string{}
	for _, s := range data.Servers {
		held[s.Server] = s.Root
	}
	if held["gopls"] != filepath.Join(root, "backend") || held["vtsls"] != filepath.Join(root, "frontend") || len(held) != 2 {
		t.Errorf("servers = %v, want gopls at backend and vtsls at frontend (%s)", held, stdout)
	}
	if n := spawns(); n != 2 {
		t.Errorf("%d language servers were started, want 2", n)
	}

	// A query after it finds its server warm: nothing new is started.
	if code, stdout, _ := runMain("workspace_symbol", "x", "--path", root); code != ExitOK && code != ExitProblems {
		t.Fatalf("workspace_symbol after start: exit %d (%s)", code, stdout)
	}
	if n := spawns(); n != 2 {
		t.Errorf("%d language servers after a query, want still 2", n)
	}
}
