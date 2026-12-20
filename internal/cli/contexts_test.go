package cli

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/relloyd/todotil/internal/config"
)

func TestContextsKeepBoardsApart(t *testing.T) {
	f := newFixture(t)
	f.addItems("home thing")
	f.ok("context", "new", "work")

	// The flag works before or after the command, and the env var too.
	f.ok("--context", "work", "add", "work thing", "--as", "a")
	f.ok("add", "another work thing", "--as", "a", "--context=work")

	assert.Equal(t, []string{"home thing"}, listTitles(f.ok("list")))
	assert.Equal(t, []string{"work thing", "another work thing"}, listTitles(f.ok("list", "--context", "work")))
	f.env[config.ContextEnv] = "work"
	assert.Equal(t, []string{"work thing", "another work thing"}, listTitles(f.ok("list")))
	assert.Equal(t, []string{"home thing"}, listTitles(f.ok("list", "--context", "default")),
		"the flag beats the environment")

	assert.DirExists(t, filepath.Join(f.paths.Home, "contexts", "work", "data"))
}

func TestContextCommands(t *testing.T) {
	f := newFixture(t)
	out := f.ok("context")
	assert.Equal(t, "default", out["default"])
	assert.Equal(t, "default", out["current"])
	assert.Len(t, out["contexts"], 1)

	f.ok("context", "new", "work")
	f.ok("context", "rename", "default", "personal")
	f.ok("context", "default", "work")
	out = f.ok("context", "list", "--context", "personal")
	assert.Equal(t, "work", out["default"])
	assert.Equal(t, "personal", out["current"])
	names := []string{}
	for _, c := range out["contexts"].([]any) {
		names = append(names, c.(map[string]any)["name"].(string))
	}
	assert.Equal(t, []string{"personal", "work"}, names)

	r := f.run("context")
	require.Equal(t, ExitOK, r.code)
	assert.Contains(t, r.stdout, "* work")
	assert.Contains(t, r.stdout, "(default)")

	f.fails(ExitError, "context", "rm", "work") // the default
	f.ok("context", "default", "personal")
	f.ok("context", "rm", "work")
	f.fails(ExitError, "context", "new", "Bad Name")
	f.fails(ExitUsage, "context", "frob")
	f.fails(ExitUsage, "context", "new")

	e := f.fails(ExitUsage, "list", "--context", "nope")
	assert.Equal(t, "unknown_context", e["code"])
	assert.Contains(t, e["message"], "personal")
	f.fails(ExitUsage, "list", "--context")
	f.fails(ExitUsage, "list", "--context=")
	f.fails(ExitUsage, "list", "--context", "")
}

func TestExportImportRoundTrip(t *testing.T) {
	f := newFixture(t)
	ids := f.addItems("plain", "with steps\n\nSee https://example.com/x\n\n- [ ] one\n- [x] two")
	claim := f.ok("claim", ids[0], "--as", "claude-1")
	f.ok("note", claim["claim"].(string), "halfway")

	r := f.run("export")
	require.Equal(t, ExitOK, r.code, r.stderr)
	lines := strings.Split(strings.TrimSpace(r.stdout), "\n")
	assert.Contains(t, lines[0], `"op":"meta"`)
	assert.Len(t, lines, 1+4, "meta + four items")
	file := filepath.Join(t.TempDir(), "export.jsonl")
	require.NoError(t, os.WriteFile(file, []byte(r.stdout), 0o600))

	f.ok("context", "new", "copy")
	out := f.ok("import", file, "--context", "copy")
	assert.EqualValues(t, 4, out["items"])

	before := f.ok("show", ids[0])
	after := f.ok("show", ids[0], "--context", "copy")
	assert.Equal(t, before, after, "IDs, claims and notes survive")
	assert.Equal(t, listTitles(f.ok("list")), listTitles(f.ok("list", "--context", "copy")))

	// Only into an empty context.
	e := f.fails(ExitError, "import", file, "--context", "copy")
	assert.Contains(t, e["message"], "already has 4 items")
}

func TestImportRejectsBadInput(t *testing.T) {
	f := newFixture(t)
	dir := t.TempDir()
	tests := map[string]string{
		"newer format": `{"op":"meta","v":99}` + "\n",
		"not json":     "nope\n",
		"put no id":    `{"op":"put","item":{"title":"x"}}` + "\n",
		"unknown op":   `{"op":"zap"}` + "\n",
		"empty":        "\n",
	}
	for name, body := range tests {
		t.Run(name, func(t *testing.T) {
			p := filepath.Join(dir, strings.ReplaceAll(name, " ", "-"))
			require.NoError(t, os.WriteFile(p, []byte(body), 0o600))
			f.fails(ExitError, "import", p)
		})
	}
	assert.Empty(t, listTitles(f.ok("list")), "nothing was written")
}
