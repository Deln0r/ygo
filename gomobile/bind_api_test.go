package gomobile_test

import (
	"bufio"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
)

var skippedLine = regexp.MustCompile(`// skipped (function|method|constructor|field) (\S+) `)

// TestBindAPI_Generated runs gobind on this package and checks what Swift
// and Kotlin get: nothing gobind skips beyond bind-skips.txt (a signature
// gomobile cannot export is left out with a comment, not an error), and
// the listeners and subdocument API present with the signatures an app
// calls. Skipped when gobind is not on PATH (CI installs it).
func TestBindAPI_Generated(t *testing.T) {
	gobind, err := exec.LookPath("gobind")
	if err != nil {
		t.Skip("gobind is not on PATH (go install golang.org/x/mobile/cmd/gobind)")
	}
	out := t.TempDir()
	// gobind also writes the Go glue, which needs golang.org/x/mobile/bind
	// in this module; it reports that and still writes the Java and
	// Objective-C sources, which is what this test reads.
	cmd := exec.Command(gobind, "-lang=java,objc", "-outdir", out, ".")
	if msg, err := cmd.CombinedOutput(); err != nil && !strings.Contains(string(msg), "golang.org/x/mobile/bind") {
		t.Fatalf("gobind: %v\n%s", err, msg)
	}
	var sources []string
	_ = filepath.WalkDir(out, func(p string, d os.DirEntry, err error) error {
		if err == nil && !d.IsDir() && (strings.HasSuffix(p, ".java") || strings.HasSuffix(p, ".objc.h")) {
			sources = append(sources, p)
		}
		return nil
	})
	if len(sources) == 0 {
		t.Fatal("gobind wrote no Java or Objective-C sources")
	}
	skips := map[string]bool{}
	var all strings.Builder
	for _, p := range sources {
		b, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		all.Write(b)
		for _, m := range skippedLine.FindAllStringSubmatch(string(b), -1) {
			skips[m[1]+" "+m[2]] = true
		}
	}
	want := map[string]bool{}
	f, err := os.Open("bind-skips.txt")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		if line := strings.TrimSpace(sc.Text()); line != "" && !strings.HasPrefix(line, "#") {
			want[line] = true
		}
	}
	var extra, gone []string
	for s := range skips {
		if !want[s] {
			extra = append(extra, s)
		}
	}
	for s := range want {
		if !skips[s] {
			gone = append(gone, s)
		}
	}
	slices.Sort(extra)
	slices.Sort(gone)
	if len(extra) > 0 {
		t.Errorf("gobind skips what bind-skips.txt does not list (an unbindable signature):\n  %s", strings.Join(extra, "\n  "))
	}
	if len(gone) > 0 {
		t.Errorf("bind-skips.txt lists what gobind no longer skips (drop it):\n  %s", strings.Join(gone, "\n  "))
	}
	text := all.String()
	for _, sig := range []string{
		"public static native Doc newDocWithOptionsJSON(byte[] optionsJSON) throws Exception;",
		"public void onXmlChange(byte[] eventJSON);",
		"public void onXmlDeepChange(byte[] eventsJSON);",
		"public void onSubdocs(SubdocsEvent e);",
		"public native void setSubdoc(String key, Doc sub) throws Exception;",
		"public native void insertSubdoc(long index, Doc sub) throws Exception;",
		"public native Doc getSubdoc(String key);",
		"public native Doc added(long i);",
		"public native void observeDeepChanges(XmlDeepChangeListener l);",
		"FOUNDATION_EXPORT GomobileDoc* _Nullable GomobileNewDocWithOptionsJSON(NSData* _Nullable optionsJSON, NSError* _Nullable* _Nullable error);",
		"- (BOOL)setSubdoc:(NSString* _Nullable)key sub:(GomobileDoc* _Nullable)sub error:(NSError* _Nullable* _Nullable)error;",
	} {
		if !strings.Contains(text, sig) {
			t.Errorf("binding lacks %s", sig)
		}
	}
}
