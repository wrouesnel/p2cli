package templating_test

import (
	"bytes"
	"compress/gzip"
	"encoding/base64"
	"errors"
	"io"
	"os"
	"os/user"
	"path/filepath"
	"strings"
	"testing"

	"github.com/flosch/pongo2/v8"
	"github.com/wrouesnel/p2cli/pkg/templating"
)

var errTest = errors.New("test error")

// failingWriter fails every write.
type failingWriter struct{}

func (failingWriter) Write([]byte) (int, error) { return 0, errTest }

// yamlFailer cannot be marshaled to YAML.
type yamlFailer struct{}

func (yamlFailer) MarshalYAML() (any, error) { return nil, errTest }

// recordingFilterSet returns a templating.FilterSet whose Chown and Chmod record their arguments
// and return err, and whose user lookups resolve every name to id.
func recordingFilterSet(id string, err error) (*templating.FilterSet, *[]int, *os.FileMode) {
	ids := []int{}
	var mode os.FileMode
	fs := &templating.FilterSet{
		OutputFileName: "out",
		Chown: func(name string, uid, gid int) error {
			ids = append(ids, uid, gid)
			return err
		},
		Chmod: func(name string, m os.FileMode) error {
			mode = m
			return err
		},
		LookupUser: func(name string) (*user.User, error) {
			if name == "missing" {
				return nil, user.UnknownUserError(name)
			}
			return &user.User{Uid: id}, nil
		},
		LookupGroup: func(name string) (*user.Group, error) {
			if name == "missing" {
				return nil, user.UnknownGroupError(name)
			}
			return &user.Group{Gid: id}, nil
		},
	}
	return fs, &ids, &mode
}

func TestFilterError(t *testing.T) {
	if got := (templating.FilterError{Reason: "reason"}).Error(); got != "reason" {
		t.Errorf("Error() = %q", got)
	}
}

func TestNewFilterSet(t *testing.T) {
	fs := templating.NewFilterSet()
	if fs.Chown == nil || fs.Chmod == nil || fs.LookupUser == nil || fs.LookupGroup == nil {
		t.Errorf("templating.NewFilterSet left a function unset: %+v", fs)
	}
}

type ownerFilter func(fs *templating.FilterSet) pongo2.FilterFunction

func TestFilterSetOwnerAndGroup(t *testing.T) {
	filters := map[string]struct {
		filter ownerFilter
		// ids is where the id lands in Chown's (uid, gid) arguments.
		ids func(id int) []int
	}{
		"SetOwner": {func(fs *templating.FilterSet) pongo2.FilterFunction { return fs.FilterSetOwner }, func(id int) []int { return []int{id, -1} }},
		"SetGroup": {func(fs *templating.FilterSet) pongo2.FilterFunction { return fs.FilterSetGroup }, func(id int) []int { return []int{-1, id} }},
	}
	for name, f := range filters {
		t.Run(name, func(t *testing.T) {
			// Integer and resolvable name inputs change ownership.
			for _, in := range []any{42, "someone"} {
				fs, ids, _ := recordingFilterSet("42", nil)
				out, err := f.filter(fs)(pongo2.AsValue(in), pongo2.AsValue(nil))
				if err != nil || out.String() != "" {
					t.Fatalf("%v: got %v, %v", in, out, err)
				}
				if want := f.ids(42); !equalInts(*ids, want) {
					t.Errorf("%v: chown ids = %v, want %v", in, *ids, want)
				}
			}

			// Writing to stdout ignores the filter.
			fs, ids, _ := recordingFilterSet("42", nil)
			fs.OutputFileName = templating.StdOutVal
			if _, err := f.filter(fs)(pongo2.AsValue(42), pongo2.AsValue(nil)); err != nil || len(*ids) != 0 {
				t.Errorf("stdout: err=%v chown=%v", err, *ids)
			}

			// Errors: unknown name, non-numeric id, wrong input type, failing chown.
			cases := []struct {
				id    string
				in    any
				chown error
			}{
				{"42", "missing", nil},
				{"S-1-5-32", "someone", nil},
				{"42", true, nil},
				{"42", 42, errTest},
			}
			for _, tc := range cases {
				fs, _, _ := recordingFilterSet(tc.id, tc.chown)
				if _, err := f.filter(fs)(pongo2.AsValue(tc.in), pongo2.AsValue(nil)); err == nil {
					t.Errorf("%+v: expected an error", tc)
				}
			}
		})
	}
}

func equalInts(a, b []int) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func TestFilterSetMode(t *testing.T) {
	fs, _, mode := recordingFilterSet("0", nil)
	if _, err := fs.FilterSetMode(pongo2.AsValue("0640"), pongo2.AsValue(nil)); err != nil {
		t.Fatal(err)
	}
	if *mode != 0o640 {
		t.Errorf("mode = %o", *mode)
	}

	fs.OutputFileName = templating.StdOutVal
	*mode = 0
	if _, err := fs.FilterSetMode(pongo2.AsValue("0640"), pongo2.AsValue(nil)); err != nil || *mode != 0 {
		t.Errorf("stdout: err=%v mode=%o", err, *mode)
	}

	failing, _, _ := recordingFilterSet("0", errTest)
	for name, tc := range map[string]struct {
		fs *templating.FilterSet
		in any
	}{
		"not a string": {fs: &templating.FilterSet{OutputFileName: "out"}, in: 640},
		"not octal":    {fs: &templating.FilterSet{OutputFileName: "out"}, in: "0981"},
		"chmod fails":  {fs: failing, in: "0640"},
	} {
		if _, err := tc.fs.FilterSetMode(pongo2.AsValue(tc.in), pongo2.AsValue(nil)); err == nil {
			t.Errorf("%s: expected an error", name)
		}
	}
}

// filterCase is a filter call and its expected string output, or an expected error.
type filterCase struct {
	name    string
	filter  pongo2.FilterFunction
	in      any
	param   any
	want    string
	wantErr bool
}

// valueString is v as a string; pongo2 does not print the contents of a []byte.
func valueString(v *pongo2.Value) string {
	if b, ok := v.Interface().([]byte); ok {
		return string(b)
	}
	return v.String()
}

func runFilterCases(t *testing.T, cases []filterCase) {
	t.Helper()
	for _, tc := range cases {
		out, err := tc.filter(pongo2.AsValue(tc.in), pongo2.AsValue(tc.param))
		switch {
		case tc.wantErr && err == nil:
			t.Errorf("%s: expected an error, got %q", tc.name, valueString(out))
		case !tc.wantErr && err != nil:
			t.Errorf("%s: unexpected error %v", tc.name, err)
		case !tc.wantErr && valueString(out) != tc.want:
			t.Errorf("%s: got %q, want %q", tc.name, valueString(out), tc.want)
		}
	}
}

func TestTextFilters(t *testing.T) {
	fs := &templating.FilterSet{}
	runFilterCases(t, []filterCase{
		{name: "indent string", filter: fs.FilterIndent, in: "a\nb", param: "> ", want: "> a\n> b"},
		{name: "indent count", filter: fs.FilterIndent, in: "a\nb", param: 2, want: "  a\n  b"},
		{name: "indent non-string", filter: fs.FilterIndent, in: 1, param: 2, wantErr: true},
		{name: "indent bad param", filter: fs.FilterIndent, in: "a", param: true, wantErr: true},

		{name: "replace all", filter: fs.FilterReplace, in: "aaa", param: []string{"a", "b"}, want: "bbb"},
		{name: "replace count", filter: fs.FilterReplace, in: "aaa", param: []string{"a", "b", "2"}, want: "bba"},
		{name: "replace bad count", filter: fs.FilterReplace, in: "aaa", param: []string{"a", "b", "x"}, wantErr: true},
		{name: "replace non-string", filter: fs.FilterReplace, in: 1, param: []string{"a", "b"}, wantErr: true},
		{name: "replace non-slice", filter: fs.FilterReplace, in: "a", param: 1, wantErr: true},
		{name: "replace wrong length", filter: fs.FilterReplace, in: "a", param: []string{"a"}, wantErr: true},
	})
}

func TestStructuredFilters(t *testing.T) {
	fs := &templating.FilterSet{}
	data := map[string]any{"a": 1}
	runFilterCases(t, []filterCase{
		{name: "json compact", filter: fs.FilterToJSON, in: data, want: `{"a":1}`},
		{name: "json indent count", filter: fs.FilterToJSON, in: data, param: 1, want: "{\n \"a\": 1\n}"},
		{name: "json indent bool", filter: fs.FilterToJSON, in: data, param: true, want: "{\n    \"a\": 1\n}"},
		{name: "json indent string", filter: fs.FilterToJSON, in: data, param: "\t", want: "{\n\t\"a\": 1\n}"},
		{name: "json unmarshalable", filter: fs.FilterToJSON, in: make(chan int), wantErr: true},

		{name: "yaml", filter: fs.FilterToYAML, in: data, want: "a: 1\n"},
		{name: "yaml unmarshalable", filter: fs.FilterToYAML, in: yamlFailer{}, wantErr: true},

		{name: "toml", filter: fs.FilterToTOML, in: data, want: "a = 1\n"},
		{name: "toml unmarshalable", filter: fs.FilterToTOML, in: "a string", wantErr: true},
	})
}

func TestEncodingFilters(t *testing.T) {
	fs := &templating.FilterSet{}
	runFilterCases(t, []filterCase{
		{name: "to_base64 string", filter: fs.FilterToBase64, in: "hi", want: "aGk="},
		{name: "to_base64 bytes", filter: fs.FilterToBase64, in: []byte("hi"), want: "aGk="},
		{name: "to_base64 other", filter: fs.FilterToBase64, in: 1, wantErr: true},

		{name: "from_base64", filter: fs.FilterFromBase64, in: "aGk=", want: "hi"},
		{name: "from_base64 non-string", filter: fs.FilterFromBase64, in: 1, wantErr: true},
		{name: "from_base64 invalid", filter: fs.FilterFromBase64, in: "!!", wantErr: true},

		{name: "string from string", filter: fs.FilterString, in: "hi", want: "hi"},
		{name: "string from bytes", filter: fs.FilterString, in: []byte("hi"), want: "hi"},
		{name: "string from other", filter: fs.FilterString, in: 1, wantErr: true},

		{name: "bytes from string", filter: fs.FilterBytes, in: "hi", want: "hi"},
		{name: "bytes from bytes", filter: fs.FilterBytes, in: []byte("hi"), want: "hi"},
		{name: "bytes from other", filter: fs.FilterBytes, in: 1, wantErr: true},

		{name: "to_gzip bad level", filter: fs.FilterToGzip, in: []byte("hi"), param: 42, wantErr: true},
		{name: "to_gzip non-bytes", filter: fs.FilterToGzip, in: "hi", wantErr: true},
		{name: "from_gzip non-bytes", filter: fs.FilterFromGzip, in: "hi", wantErr: true},
		{name: "from_gzip bad header", filter: fs.FilterFromGzip, in: []byte("not gzip"), wantErr: true},
	})
}

func TestGzipRoundTrip(t *testing.T) {
	fs := &templating.FilterSet{}
	for _, level := range []any{nil, gzip.BestSpeed} {
		zipped, err := fs.FilterToGzip(pongo2.AsValue([]byte("hello")), pongo2.AsValue(level))
		if err != nil {
			t.Fatal(err)
		}
		unzipped, err := fs.FilterFromGzip(zipped, pongo2.AsValue(nil))
		if err != nil || valueString(unzipped) != "hello" {
			t.Errorf("level %v: got %v, %v", level, unzipped, err)
		}
	}

	// A valid header followed by a truncated body fails while reading.
	zipped, _ := fs.FilterToGzip(pongo2.AsValue([]byte(strings.Repeat("hello", 100))), pongo2.AsValue(nil))
	b, ok := zipped.Interface().([]byte)
	if !ok {
		t.Fatalf("to_gzip returned %T", zipped.Interface())
	}
	if _, err := fs.FilterFromGzip(pongo2.AsValue(b[:len(b)-10]), pongo2.AsValue(nil)); err == nil {
		t.Error("truncated gzip: expected an error")
	}

	// Check the encoding against the standard library, too.
	if got, _ := fs.FilterToBase64(pongo2.AsValue([]byte{0xff}), pongo2.AsValue(nil)); got.String() != base64.StdEncoding.EncodeToString([]byte{0xff}) {
		t.Errorf("to_base64: %v", got)
	}
}

func writeFile(t *testing.T, path, content string) string {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestLoadRaw(t *testing.T) {
	dir := t.TempDir()
	tmpl := templating.LoadRaw(writeFile(t, filepath.Join(dir, "f"), "{{ raw }}"))
	if tmpl == nil || string(tmpl.Raw) != "{{ raw }}" || tmpl.Template != nil {
		t.Errorf("templating.LoadRaw = %+v", tmpl)
	}
	if templating.LoadRaw(dir) != nil {
		t.Error("templating.LoadRaw of a directory should fail")
	}
}

func TestLoadTemplate(t *testing.T) {
	dir := t.TempDir()
	path := writeFile(t, filepath.Join(dir, "t"), "{{ 'a'|upper }}{{ v|shout }}")
	shout := func(in *pongo2.Value, _ *pongo2.Value) (*pongo2.Value, error) {
		return pongo2.AsValue(in.String() + "!"), nil
	}
	// upper is a pongo2 builtin, so registering it replaces it.
	lower := func(in *pongo2.Value, _ *pongo2.Value) (*pongo2.Value, error) {
		return pongo2.AsValue(strings.ToLower(in.String())), nil
	}
	tmpl := templating.LoadTemplate(path, templating.SetOptions{Filters: map[string]pongo2.FilterFunction{"shout": shout, "upper": lower}})
	if tmpl == nil {
		t.Fatal("templating.LoadTemplate failed")
	}
	out, err := tmpl.Template.Execute(pongo2.Context{"v": "x"})
	if err != nil || out != "ax!" {
		t.Errorf("got %q, %v", out, err)
	}

	if templating.LoadTemplate(filepath.Join(dir, "missing"), templating.SetOptions{}) != nil {
		t.Error("missing template should fail")
	}
	if templating.LoadTemplate(path, templating.SetOptions{Filters: map[string]pongo2.FilterFunction{"bad": nil}}) != nil {
		t.Error("a nil filter should fail")
	}
	if templating.LoadTemplate(writeFile(t, filepath.Join(dir, "bad"), "{% if %}"), templating.SetOptions{}) != nil {
		t.Error("an unparseable template should fail")
	}
}

func TestNewSetErrors(t *testing.T) {
	if _, err := (templating.SetOptions{}).NewSet(filepath.Join(t.TempDir(), "missing", "t")); err == nil {
		t.Error("a template in a missing directory should fail")
	}

	// A relative path can't be resolved once the working directory is gone.
	gone := t.TempDir()
	t.Chdir(gone)
	if err := os.Remove(gone); err != nil {
		t.Fatal(err)
	}
	if _, err := filepath.Abs("t"); err == nil {
		t.Skip("this platform resolves paths in a deleted working directory")
	}
	if _, err := (templating.SetOptions{}).NewSet("t"); err == nil {
		t.Error("an unresolvable template path should fail")
	}
}

// testEngine returns an engine writing to w. With finalized set, it also returns a
// finalizer which records that it ran and returns finalizerErr.
func testEngine(w io.Writer, finalizerErr error, finalized *bool) *templating.TemplateEngine {
	return &templating.TemplateEngine{PrepareOutput: func(pongo2.Context, string) (io.Writer, func() error, error) {
		if finalized == nil {
			return w, nil, nil
		}
		return w, func() error { *finalized = true; return finalizerErr }, nil
	}}
}

// engineTemplates are a rendered and a raw template, with their output for engineContext.
func engineTemplates(t *testing.T) map[string]struct {
	tmpl *templating.LoadedTemplate
	want string
} {
	t.Helper()
	tmpl, err := pongo2.NewSet("test", pongo2.DefaultLoader).FromString("{{ v }}")
	if err != nil {
		t.Fatal(err)
	}
	return map[string]struct {
		tmpl *templating.LoadedTemplate
		want string
	}{
		"rendered": {&templating.LoadedTemplate{Template: tmpl}, "value"},
		"raw":      {&templating.LoadedTemplate{Raw: []byte("{{ v }}")}, "{{ v }}"},
	}
}

var engineContext = pongo2.Context{"v": "value"} //nolint:gochecknoglobals

func TestExecuteTemplate(t *testing.T) {
	for name, tc := range engineTemplates(t) {
		for _, withFinalizer := range []bool{false, true} {
			buf := new(bytes.Buffer)
			var finalized bool
			fp := &finalized
			if !withFinalizer {
				fp = nil
			}
			fs := &templating.FilterSet{}
			if err := testEngine(buf, nil, fp).ExecuteTemplate(fs, tc.tmpl, engineContext, "the-output"); err != nil {
				t.Fatalf("%s: %v", name, err)
			}
			if buf.String() != tc.want || finalized != withFinalizer {
				t.Errorf("%s: got %q finalized=%v", name, buf.String(), finalized)
			}
			// The output file name is passed to the file attribute filters.
			if tc.tmpl.Template != nil && fs.OutputFileName != "the-output" {
				t.Errorf("%s: OutputFileName = %q", name, fs.OutputFileName)
			}
		}
	}
}

func TestExecuteTemplateErrors(t *testing.T) {
	for name, tc := range engineTemplates(t) {
		// A failing write still runs the finalizer.
		var finalized bool
		if err := testEngine(failingWriter{}, nil, &finalized).ExecuteTemplate(&templating.FilterSet{}, tc.tmpl, engineContext, "out"); err == nil || !finalized {
			t.Errorf("%s: failing write: err=%v finalized=%v", name, err, finalized)
		}

		// A failing finalizer is reported.
		if err := testEngine(io.Discard, errTest, &finalized).ExecuteTemplate(&templating.FilterSet{}, tc.tmpl, engineContext, "out"); !errors.Is(err, errTest) {
			t.Errorf("%s: failing finalizer: err=%v", name, err)
		}

		failing := &templating.TemplateEngine{PrepareOutput: func(pongo2.Context, string) (io.Writer, func() error, error) {
			return nil, nil, errTest
		}}
		if err := failing.ExecuteTemplate(&templating.FilterSet{}, tc.tmpl, engineContext, "out"); !errors.Is(err, errTest) {
			t.Errorf("%s: PrepareOutput error: %v", name, err)
		}
	}
}
