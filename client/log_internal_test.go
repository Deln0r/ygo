package client

import (
	"strings"
	"testing"
)

// TestLog_RedactErr: credentials and queries leave every URL form a dial
// error can quote, URLs that do not parse included.
func TestLog_RedactErr(t *testing.T) {
	for _, tc := range []struct {
		configured, text string
		secrets          []string
	}{
		{"ws://user:p@ss@host/c", `client: dial ws://user:p@ss@host/c/doc: Get "http://user:***@host/c/doc": refused`, []string{"p@ss", "user", "ss@"}},
		{"ws://user:p w@host", `client: dial ws://user:p w@host/doc: parse "ws://user:p w@host/doc": invalid character " " in host name`, []string{"p w", "user", " w@"}},
		{"ws://user:pa/ss@host", `client: dial ws://user:pa/ss@host/doc: parse "ws://user:pa/ss@host/doc": invalid port ":pa" after host`, []string{"pa/ss", "user"}},
		{"ws://user:TOPSECRET#1@host", `client: dial ws://user:TOPSECRET#1@host/doc: parse "ws://user:TOPSECRET": invalid port ":TOPSECRET" after host`, []string{"TOPSECRET", "user"}},
		{"ws://host/c?token=SECRET", `client: dial ws://host/c?token=SECRET/doc: Get "http://host/c?token=SECRET/doc": refused`, []string{"SECRET", "token"}},
		{"wss://host/c#frag=SECRET", `client: dial wss://host/c#frag=SECRET: refused`, []string{"SECRET"}},
	} {
		got := redactErr(tc.configured, tc.text)
		for _, s := range tc.secrets {
			if strings.Contains(got, s) {
				t.Errorf("%s: %q leaks %q", tc.configured, got, s)
			}
		}
		if !strings.Contains(got, "://") {
			t.Errorf("%s: %q lost the URL", tc.configured, got)
		}
	}
	// Ordinary text and a URL without secrets are kept.
	plain := "client: dial ws://host/c/doc: connection refused"
	if got := redactErr("ws://host/c", plain); got != plain {
		t.Errorf("%q", got)
	}
	if got := redactErr("ws://host", strings.Repeat("e", 5000)); len(got) > maxLoggedErr+40 {
		t.Errorf("%d bytes", len(got))
	}
}
