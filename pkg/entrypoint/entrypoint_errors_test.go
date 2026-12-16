package entrypoint_test

import (
	"archive/tar"
	"bytes"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/wrouesnel/p2cli/pkg/entrypoint"
)

var errWrite = errors.New("write failed")

// limitWriter accepts n bytes, then fails.
type limitWriter struct{ n int }

func (w *limitWriter) Write(p []byte) (int, error) {
	if len(p) > w.n {
		written := w.n
		w.n = 0
		return written, errWrite
	}
	w.n -= len(p)
	return len(p), nil
}

// p2Run is one Entrypoint invocation.
type p2Run struct {
	args   []string
	env    map[string]string
	stdin  string
	stdout io.Writer
}

func (r p2Run) run() (int, string) {
	out := new(bytes.Buffer)
	stdout := r.stdout
	if stdout == nil {
		stdout = out
	}
	stderr := new(bytes.Buffer)
	exit := entrypoint.Entrypoint(entrypoint.LaunchArgs{
		StdIn:  strings.NewReader(r.stdin),
		StdOut: stdout,
		StdErr: stderr,
		Env:    r.env,
		Args:   r.args,
	})
	return exit, out.String() + stderr.String()
}

// tree creates files (path -> content) under a new temporary directory and returns it.
// A path ending in "/" is created as a directory.
func tree(t *testing.T, files map[string]string) string {
	t.Helper()
	root := t.TempDir()
	for name, content := range files {
		p := filepath.Join(root, filepath.FromSlash(name))
		if strings.HasSuffix(name, "/") {
			if err := os.MkdirAll(p, 0o755); err != nil {
				t.Fatal(err)
			}
			continue
		}
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return root
}

// tarEntries reads a complete tar file, failing on a missing end-of-archive marker.
func tarEntries(t *testing.T, data []byte) map[string]*tar.Header {
	t.Helper()
	const trailer = 1024
	if len(data) < trailer || !bytes.Equal(data[len(data)-trailer:], make([]byte, trailer)) {
		t.Fatalf("tar file of %d bytes has no end-of-archive marker", len(data))
	}
	entries := map[string]*tar.Header{}
	reader := tar.NewReader(bytes.NewReader(data))
	for {
		header, err := reader.Next()
		if errors.Is(err, io.EOF) {
			return entries
		}
		if err != nil {
			t.Fatal(err)
		}
		entries[header.Name] = header
	}
}

func TestEntrypointFailures(t *testing.T) {
	dir := tree(t, map[string]string{
		"t.p2":           "{{ A }}",
		"runtime-error":  `{{ "not octal"|SetMode }}`,
		"bad-syntax":     "{% if %}",
		"data.txt":       "A=1",
		"data.json":      "{not json",
		"no-equals.env":  "A",
		"unquoted.env":   "A='x",
		"array.env":      "A=a b",
		"long.env":       "A=" + strings.Repeat("x", 70*1024),
		"templates/x":    "{{ A }}",
		"badtemplates/x": "{% if %}",
		"output-file":    "",
		"output-dir/":    "",
	})
	tpl := filepath.Join(dir, "t.p2")
	missing := filepath.Join(dir, "missing", "file")
	templates := filepath.Join(dir, "templates")
	outputDir := filepath.Join(dir, "output-dir")
	j := func(name string) string { return filepath.Join(dir, name) }

	cases := map[string][]string{
		"unknown flag":                   {"--nope"},
		"envkey is not a format":         {"-f", "envkey", "-i", "A", "-t", tpl},
		"missing template":               {"-t", missing},
		"unparseable template":           {"-t", j("bad-syntax")},
		"template runtime error":         {"-t", j("runtime-error"), "-o", j("out")},
		"unknown custom filter":          {"--enable-filters=nope", "-t", tpl},
		"unknown data extension":         {"-i", j("data.txt"), "-t", tpl},
		"env key without input":          {"--use-env-key", "-f", "json", "-t", tpl},
		"missing data file":              {"-f", "env", "-i", missing, "-t", tpl},
		"missing json file":              {"-i", missing + ".json", "-t", tpl},
		"invalid json":                   {"-i", j("data.json"), "-t", tpl},
		"env line without equals":        {"-i", j("no-equals.env"), "-t", tpl},
		"env value with unclosed quote":  {"-i", j("unquoted.env"), "-t", tpl},
		"env value with two words":       {"-i", j("array.env"), "-t", tpl},
		"env line too long":              {"-i", j("long.env"), "-t", tpl},
		"output in missing directory":    {"-t", tpl, "-o", missing},
		"tar file in missing directory":  {"--directory-mode", "-t", templates, "-o", "out", "--tar", missing},
		"tar without directory or name":  {"-t", tpl, "--tar", j("x.tar")},
		"directory mode, missing input":  {"--directory-mode", "-t", missing, "-o", outputDir},
		"directory mode, input is file":  {"--directory-mode", "-t", tpl, "-o", outputDir},
		"directory mode, output is file": {"--directory-mode", "-t", templates, "-o", j("output-file")},
		"directory mode, missing output": {"--directory-mode", "-t", templates, "-o", missing},
		"directory mode, bad template":   {"--directory-mode", "-t", j("badtemplates"), "-o", outputDir},
	}
	for name, args := range cases {
		t.Run(name, func(t *testing.T) {
			if exit, out := (p2Run{args: args, env: map[string]string{"A": "1"}}).run(); exit == 0 {
				t.Errorf("expected failure, got exit 0: %s", out)
			}
		})
	}
}

func TestEntrypointInputOptions(t *testing.T) {
	dir := tree(t, map[string]string{
		"t.p2":      "{{ A }}|{{ B }}",
		"root.p2":   "{{ root.A }}",
		"data.json": `{"A": "file", "B": "file"}`,
		"empty.env": "A=\nB=b",
	})
	j := func(name string) string { return filepath.Join(dir, name) }
	env := map[string]string{"A": "env", "not-an-identifier": "x"}

	for name, tc := range map[string]struct {
		args []string
		want string
	}{
		"environment":                       {[]string{"-t", j("t.p2")}, "env|"},
		"include-env with the environment":  {[]string{"--include-env", "-t", j("t.p2")}, "env|"},
		"include-env overrides a data file": {[]string{"--include-env", "-i", j("data.json"), "-t", j("t.p2")}, "env|file"},
		"input root key":                    {[]string{"--input-root-key=root", "-i", j("data.json"), "-t", j("root.p2")}, "file"},
		"empty env file value":              {[]string{"-i", j("empty.env"), "-t", j("t.p2")}, "|b"},
		"invalid logging level is ignored":  {[]string{"--logging.level=bogus", "-t", j("t.p2")}, "env|"},
	} {
		t.Run(name, func(t *testing.T) {
			exit, out := (p2Run{args: tc.args, env: env}).run()
			if exit != 0 || out != tc.want {
				t.Errorf("exit %d, output %q, want %q", exit, out, tc.want)
			}
		})
	}
}

func TestReadRawInputRejectsEnvironmentSource(t *testing.T) {
	if _, err := entrypoint.ReadRawInput(nil, nil, "x", entrypoint.SourceEnv); err == nil {
		t.Error("expected an error")
	}
}

func TestCustomFilterErrors(t *testing.T) {
	dir := tree(t, map[string]string{"a-file": "", "a-dir/": ""})
	j := func(name string) string { return filepath.Join(dir, name) }
	templates := map[string]string{
		"write_file, input not a string": `{{ 1|write_file:"x" }}`,
		"write_file, param not a string": `{{ "a"|write_file:1 }}`,
		"write_file, cannot open":        `{{ "a"|write_file:"` + j("a-dir") + `" }}`,
		"make_dirs, param not a string":  `{{ "a"|make_dirs:1 }}`,
		"make_dirs, cannot create":       `{{ "a"|make_dirs:"` + j("a-file/sub") + `" }}`,
	}
	if _, err := os.Stat("/dev/full"); err == nil {
		templates["write_file, write fails"] = `{{ "a"|write_file:"/dev/full" }}`
	}
	for name, content := range templates {
		t.Run(name, func(t *testing.T) {
			tpl := filepath.Join(t.TempDir(), "t")
			if err := os.WriteFile(tpl, []byte(content), 0o600); err != nil {
				t.Fatal(err)
			}
			exit, out := (p2Run{args: []string{"--enable-filters=write_file,make_dirs", "-t", tpl}}).run()
			if exit == 0 {
				t.Errorf("expected failure, got exit 0: %s", out)
			}
		})
	}
}

func TestNoopFilters(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "written")
	tpl := filepath.Join(dir, "t")
	content := `{{ "a"|make_dirs:"` + filepath.Join(dir, "made") + `"|write_file:"` + target + `" }}`
	if err := os.WriteFile(tpl, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	exit, out := (p2Run{args: []string{"--enable-noop-filters", "-t", tpl}}).run()
	if exit != 0 || out != "a" {
		t.Fatalf("exit %d, output %q", exit, out)
	}
	for _, p := range []string{target, filepath.Join(dir, "made")} {
		if _, err := os.Stat(p); err == nil {
			t.Errorf("no-op filters created %s", p)
		}
	}
}

func TestTarOutput(t *testing.T) {
	dir := tree(t, map[string]string{
		"templates/attrs":    `{{ 1234|SetOwner }}{{ 5678|SetGroup }}{{ "0600"|SetMode }}attrs`,
		"templates/sub/file": "{{ A }}",
	})
	env := map[string]string{"A": "a"}

	// Directory mode to stdout: file attribute filters set the header fields.
	stdout := new(bytes.Buffer)
	exit, out := (p2Run{
		args:   []string{"--directory-mode", "-t", filepath.Join(dir, "templates"), "-o", "prefix", "--tar", "-"},
		env:    env,
		stdout: stdout,
	}).run()
	if exit != 0 {
		t.Fatalf("exit %d: %s", exit, out)
	}
	entries := tarEntries(t, stdout.Bytes())
	attrs, ok := entries["prefix/attrs"]
	if !ok || attrs.Uid != 1234 || attrs.Gid != 5678 || attrs.Mode != 0o600 || attrs.Size != int64(len("attrs")) {
		t.Errorf("prefix/attrs header: %+v", attrs)
	}
	if _, ok := entries["prefix/sub/file"]; !ok {
		t.Errorf("prefix/sub/file missing from %v", entries)
	}
}

func TestTarOutputSingleTemplate(t *testing.T) {
	dir := tree(t, map[string]string{"single": "{{ A }}"})
	env := map[string]string{"A": "a"}

	// A single template is stored under its --output name.
	tarPath := filepath.Join(dir, "single.tar")
	if exit, out := (p2Run{args: []string{"-t", filepath.Join(dir, "single"), "-o", "out/name", "--tar", tarPath}, env: env}).run(); exit != 0 {
		t.Fatalf("exit %d: %s", exit, out)
	}
	data, err := os.ReadFile(tarPath)
	if err != nil {
		t.Fatal(err)
	}
	if entries := tarEntries(t, data); len(entries) != 1 || entries["out/name"] == nil {
		t.Errorf("single template tar entries: %v", entries)
	}
}

func TestTarOutputWriteErrors(t *testing.T) {
	dir := tree(t, map[string]string{"single": "{{ A }}"})
	env := map[string]string{"A": "a"}

	// Failing writes: at the first header, and after the first header.
	for _, limit := range []int{0, 512} {
		exit, _ := (p2Run{
			args:   []string{"-t", filepath.Join(dir, "single"), "-o", "name", "--tar", "-"},
			env:    env,
			stdout: &limitWriter{n: limit},
		}).run()
		if exit == 0 {
			t.Errorf("write failing after %d bytes: expected failure", limit)
		}
	}
}

func TestDirectoryModeOutputErrors(t *testing.T) {
	dir := tree(t, map[string]string{
		"templates/sub/file": "x",
		"templates/other":    "x",
		// sub can't be created as a directory, and other can't be opened as a file.
		"output/sub":    "",
		"output/other/": "",
	})
	origDir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	exit, _ := (p2Run{args: []string{"--directory-mode", "-t", filepath.Join(dir, "templates"), "-o", filepath.Join(dir, "output")}}).run()
	if exit == 0 {
		t.Error("expected failure")
	}
	if cwd, _ := os.Getwd(); cwd != origDir {
		t.Errorf("working directory left at %s", cwd)
	}
}

func TestDirectoryModeUnreadableDirectory(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root can read any directory")
	}
	dir := tree(t, map[string]string{"templates/locked/file": "x"})
	locked := filepath.Join(dir, "templates", "locked")
	if err := os.Chmod(locked, 0); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.Chmod(locked, 0o755) }()
	exit, _ := (p2Run{args: []string{"--directory-mode", "-t", filepath.Join(dir, "templates"), "-o", t.TempDir()}}).run()
	if exit == 0 {
		t.Error("expected failure")
	}
}

func TestDeletedWorkingDirectory(t *testing.T) {
	tpl := filepath.Join(t.TempDir(), "t")
	if err := os.WriteFile(tpl, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	gone := t.TempDir()
	t.Chdir(gone)
	if err := os.Remove(gone); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Getwd(); err == nil {
		t.Skip("this platform reports a deleted working directory")
	}
	if exit, _ := (p2Run{args: []string{"-t", tpl}}).run(); exit == 0 {
		t.Error("expected failure")
	}
}
