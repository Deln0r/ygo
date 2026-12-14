package ygo_test

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"go/format"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"testing"
	"time"
)

// docSampleExempt lists the Markdown files under docs/ whose Go blocks
// are not checked: design notes and references that show fragments of
// code on purpose.
var docSampleExempt = map[string]bool{
	"docs/logging.md":                true,
	"docs/tech-debt.md":              true,
	"docs/undo-manager-design.md":    true,
	"docs/yjs-architecture-notes.md": true,
	"docs/yserve.md":                 true,
}

// docSample is one ```go block of a guide.
type docSample struct {
	file     string
	line     int
	code     string
	fragment string // the name after "<!-- fragment:", if marked
	output   string // what follows "Output:" in the ```text block after it
	hasOut   bool
}

var fragmentMark = regexp.MustCompile(`^<!--\s*fragment:\s*([A-Za-z0-9_]+)\s*-->$`)

// readDocSamples returns the Go blocks of one Markdown file.
func readDocSamples(t *testing.T, path, rel string) []docSample {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	var out []docSample
	var lines []string
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 1<<20), 1<<20)
	for sc.Scan() {
		lines = append(lines, sc.Text())
	}
	prevText := func(i int) string { // the nearest non-blank line before i
		for j := i - 1; j >= 0; j-- {
			if s := strings.TrimSpace(lines[j]); s != "" {
				return s
			}
		}
		return ""
	}
	for i := 0; i < len(lines); i++ {
		fence := strings.TrimSpace(lines[i])
		if !strings.HasPrefix(fence, "```") {
			continue
		}
		lang := strings.TrimSpace(strings.TrimLeft(fence, "`"))
		end := i + 1
		for end < len(lines) && strings.TrimSpace(lines[end]) != "```" {
			end++
		}
		if lang == "go" {
			s := docSample{file: rel, line: i + 1, code: strings.Join(lines[i+1:end], "\n") + "\n"}
			if m := fragmentMark.FindStringSubmatch(prevText(i)); m != nil {
				s.fragment = m[1]
			}
			// An Output block right after it (blank lines between allowed).
			j := end + 1
			for j < len(lines) && strings.TrimSpace(lines[j]) == "" {
				j++
			}
			if j+1 < len(lines) && strings.TrimSpace(lines[j]) == "```text" && strings.TrimSpace(lines[j+1]) == "Output:" {
				k := j + 2
				for k < len(lines) && strings.TrimSpace(lines[k]) != "```" {
					k++
				}
				s.output = strings.Join(lines[j+2:k], "\n")
				s.hasOut = true
			}
			out = append(out, s)
		}
		i = end
	}
	return out
}

// TestDocSamples checks the Go code of README.md and the guides in docs/:
// every ```go block is a complete program, which must build, and which
// runs with its printed output compared when a ```text block starting
// "Output:" follows it; or it is marked <!-- fragment: Name --> on the
// line before, naming a test or example function of the repository that
// exercises the same calls. Set YGO_DOC_SAMPLES=1 to run it (CI's docs
// job does): it builds every sample.
func TestDocSamples(t *testing.T) {
	if os.Getenv("YGO_DOC_SAMPLES") != "1" {
		t.Skip("YGO_DOC_SAMPLES=1 runs the documentation samples")
	}
	root, err := filepath.Abs(".")
	if err != nil {
		t.Fatal(err)
	}
	files := []string{"README.md"}
	docs, _ := filepath.Glob(filepath.Join(root, "docs", "*.md"))
	for _, p := range docs {
		rel, _ := filepath.Rel(root, p)
		if !docSampleExempt[filepath.ToSlash(rel)] {
			files = append(files, filepath.ToSlash(rel))
		}
	}
	funcs := repoFuncs(t, root)

	var samples []docSample
	for _, rel := range files {
		samples = append(samples, readDocSamples(t, filepath.Join(root, rel), rel)...)
	}
	tmp := t.TempDir()
	overlay := map[string]string{}
	type built struct {
		s   docSample
		pkg string
		bin string
	}
	var progs []built
	for i, s := range samples {
		where := fmt.Sprintf("%s:%d", s.file, s.line)
		if s.fragment != "" {
			bodies, ok := funcs[s.fragment]
			if !ok {
				t.Errorf("%s: fragment names %s, which no Go file of the repository declares", where, s.fragment)
				continue
			}
			// Every pkg.Name and every Field: the fragment shows must
			// appear in the function it names, so the name is a test of
			// those calls and not any function.
			for _, tok := range fragmentTokens(s.code) {
				found := false
				for _, b := range bodies {
					if strings.Contains(b, tok) {
						found = true
						break
					}
				}
				if !found {
					t.Errorf("%s: fragment shows %s, which %s does not use", where, tok, s.fragment)
				}
			}
			continue
		}
		if !startsWithPackageMain(s.code) {
			t.Errorf("%s: a Go block that is not a complete program (package main) needs <!-- fragment: TestOrExampleName --> on the line before", where)
			continue
		}
		if f, err := format.Source([]byte(s.code)); err == nil && string(f) != s.code {
			t.Errorf("%s: not gofmt-formatted; gofmt gives\n%s", where, f)
		}
		name := fmt.Sprintf("s%03d", i)
		src := filepath.Join(tmp, name+".go")
		if err := os.WriteFile(src, []byte(s.code), 0o644); err != nil {
			t.Fatal(err)
		}
		// A directory that does not exist: the overlay supplies its file.
		overlay[filepath.Join(root, "internal", "docsamples_"+name, "main.go")] = src
		progs = append(progs, built{s, "./internal/docsamples_" + name, filepath.Join(tmp, "bin", name)})
	}
	if len(progs) == 0 {
		return
	}
	ov, _ := json.Marshal(map[string]any{"Replace": overlay})
	ovPath := filepath.Join(tmp, "overlay.json")
	if err := os.WriteFile(ovPath, ov, 0o644); err != nil {
		t.Fatal(err)
	}
	gobin := filepath.Join(runtime.GOROOT(), "bin", "go")
	if _, err := os.Stat(gobin); err != nil {
		gobin = "go"
	}
	for _, p := range progs {
		where := fmt.Sprintf("%s:%d", p.s.file, p.s.line)
		cmd := exec.Command(gobin, "build", "-overlay="+ovPath, "-o", p.bin, p.pkg)
		cmd.Dir = root
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Errorf("%s: does not build:\n%s", where, out)
			continue
		}
		if !p.s.hasOut {
			continue
		}
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		run := exec.CommandContext(ctx, p.bin)
		var stdout, stderr bytes.Buffer
		run.Stdout, run.Stderr = &stdout, &stderr
		err := run.Run()
		cancel()
		if err != nil {
			t.Errorf("%s: run: %v\n%s", where, err, stderr.String())
			continue
		}
		if got, want := trimLines(stdout.String()), trimLines(p.s.output); got != want {
			t.Errorf("%s: printed\n%s\nthe page shows\n%s", where, got, want)
		}
	}
}

func startsWithPackageMain(code string) bool {
	for _, line := range strings.Split(code, "\n") {
		s := strings.TrimSpace(line)
		if s == "" || strings.HasPrefix(s, "//") {
			continue
		}
		return s == "package main"
	}
	return false
}

func trimLines(s string) string {
	lines := strings.Split(strings.TrimRight(s, "\n"), "\n")
	for i, l := range lines {
		lines[i] = strings.TrimRight(l, " \t")
	}
	return strings.Join(lines, "\n")
}

var (
	funcDecl    = regexp.MustCompile(`(?m)^func (?:\([^)]*\) )?([A-Za-z0-9_]+)\(`)
	selectorTok = regexp.MustCompile(`\b[A-Za-z_][A-Za-z0-9_]*\.[A-Z][A-Za-z0-9_]*\b`)
	fieldKeyTok = regexp.MustCompile(`\b([A-Z][A-Za-z0-9_]*):`)
)

// fragmentTokens returns the qualified names (pkg.Name) and composite
// literal keys (Field:) a fragment shows.
func fragmentTokens(code string) []string {
	seen := map[string]bool{}
	var out []string
	add := func(s string) {
		if !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	for _, m := range selectorTok.FindAllString(code, -1) {
		add(m)
	}
	for _, m := range fieldKeyTok.FindAllStringSubmatch(code, -1) {
		add(m[1] + ":")
	}
	return out
}

// repoFuncs returns the source of every function declared in the
// repository's Go files (every module), by name: from its func line to
// the next top-level func, for fragment marks.
func repoFuncs(t *testing.T, root string) map[string][]string {
	t.Helper()
	funcs := map[string][]string{}
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			switch d.Name() {
			case ".git", "node_modules", "testdata", "target":
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(p, ".go") {
			return nil
		}
		b, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		locs := funcDecl.FindAllSubmatchIndex(b, -1)
		for i, m := range locs {
			end := len(b)
			if i+1 < len(locs) {
				end = locs[i+1][0]
			}
			name := string(b[m[2]:m[3]])
			funcs[name] = append(funcs[name], string(b[m[0]:end]))
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return funcs
}
