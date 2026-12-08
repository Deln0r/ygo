package webhook

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"sort"
	"strings"
	"unicode/utf8"

	"github.com/Deln0r/ygo/internal/anyval"
	"github.com/Deln0r/ygo/internal/jsview"
)

// SignatureHeader is the request header that carries the body's
// signature: "sha256=" and the hex HMAC-SHA256 of the body with
// Config.Secret as the key, as Hocuspocus signs (an empty secret is an
// empty key; the header is always sent).
const SignatureHeader = "X-Hocuspocus-Signature-256"

// sign is the SignatureHeader value for body.
func sign(secret string, body []byte) string {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(body)
	return "sha256=" + hex.EncodeToString(mac.Sum(nil))
}

// VerifySignature reports whether header, a SignatureHeader value, signs
// body with secret. Receivers check it before trusting a request; the
// comparison takes constant time.
func VerifySignature(body []byte, secret, header string) bool {
	const prefix = "sha256="
	if !strings.HasPrefix(header, prefix) {
		return false
	}
	got, err := hex.DecodeString(header[len(prefix):])
	if err != nil {
		return false
	}
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(body)
	return hmac.Equal(got, mac.Sum(nil))
}

// requestInfo is what a payload says of the request behind it: the
// headers and the query parameters, already written as JSON.
type requestInfo struct {
	headers, params []byte
}

var emptyObject = []byte("{}")

// requestInfoOf writes r's headers as Node's IncomingMessage.headers
// holds them (Hocuspocus 2 and 3 send that object; 4 sends {}, which
// noHeaders asks for) and its query as Hocuspocus 4's requestParameters.
// A nil r (a server write, the document's own change) gives {} for both,
// as a Hocuspocus DirectConnection does.
func requestInfoOf(r *http.Request, noHeaders bool) requestInfo {
	if r == nil {
		return requestInfo{headers: emptyObject, params: emptyObject}
	}
	info := requestInfo{headers: emptyObject, params: urlSearchParams(r.URL.RawQuery)}
	if !noHeaders {
		info.headers = nodeHeaders(r)
	}
	return info
}

// nodeDiscarded are the headers Node keeps the first value of
// (lib/_http_incoming.js, matchKnownFields).
var nodeDiscarded = map[string]bool{
	"content-type": true, "content-length": true, "user-agent": true, "referer": true,
	"host": true, "authorization": true, "proxy-authorization": true,
	"if-modified-since": true, "if-unmodified-since": true, "from": true,
	"location": true, "max-forwards": true, "retry-after": true, "etag": true,
	"last-modified": true, "server": true, "age": true, "expires": true,
}

// nodeHeaders writes r's headers as Node's IncomingMessage.headers:
// lower-case names; set-cookie an array; cookie values joined with "; ";
// the headers Node discards repeats of, their first value; any other
// joined with ", ". Go's http.Header keeps no order, so the names are
// sorted (Node keeps the order they came in). Go moves Host out of the
// header map; it is put back.
func nodeHeaders(r *http.Request) []byte {
	type field struct {
		name   string
		values []string
	}
	byName := map[string]*field{}
	add := func(name string, values []string) {
		name = strings.ToLower(name)
		f := byName[name]
		if f == nil {
			f = &field{name: name}
			byName[name] = f
		}
		f.values = append(f.values, values...)
	}
	if r.Host != "" {
		add("host", []string{latin1(r.Host)})
	}
	for name, values := range r.Header {
		vs := make([]string, len(values))
		for i, v := range values {
			vs[i] = latin1(v)
		}
		add(name, vs)
	}
	names := make([]string, 0, len(byName))
	for n := range byName {
		names = append(names, n)
	}
	sort.Strings(names)
	b := []byte{'{'}
	for i, n := range names {
		f := byName[n]
		if i > 0 {
			b = append(b, ',')
		}
		b = anyval.AppendStringify(b, n)
		b = append(b, ':')
		switch {
		case n == "set-cookie":
			vals := make([]any, len(f.values))
			for i, v := range f.values {
				vals[i] = v
			}
			b = anyval.AppendStringify(b, vals)
		case n == "cookie":
			b = anyval.AppendStringify(b, strings.Join(f.values, "; "))
		case nodeDiscarded[n]:
			b = anyval.AppendStringify(b, f.values[0])
		default:
			b = anyval.AppendStringify(b, strings.Join(f.values, ", "))
		}
	}
	return append(b, '}')
}

// latin1 is a header value as Node reads it: each byte one character
// (Latin-1), whatever UTF-8 it may hold.
func latin1(s string) string {
	for i := 0; i < len(s); i++ {
		if s[i] >= 0x80 {
			r := make([]rune, len(s))
			for j := 0; j < len(s); j++ {
				r[j] = rune(s[j])
			}
			return string(r)
		}
	}
	return s
}

// urlSearchParams writes Object.fromEntries(new URLSearchParams(query))
// for a query, as Hocuspocus 4's requestParameters: the WHATWG
// application/x-www-form-urlencoded parser ('&' separates, the first '='
// splits name from value, '+' is a space, a '%' not followed by two hex
// digits stays as it is, bytes that are not UTF-8 become U+FFFD), each
// name at its first place with its last value, array-index names first.
func urlSearchParams(query string) []byte {
	var keys []string
	vals := map[string]any{}
	for _, part := range strings.Split(query, "&") {
		if part == "" {
			continue
		}
		name, value, _ := strings.Cut(part, "=")
		name, value = formDecode(name), formDecode(value)
		if _, ok := vals[name]; !ok {
			keys = append(keys, name)
		}
		vals[name] = value
	}
	return anyval.AppendStringify(nil, &anyval.Object{Keys: anyval.JSOrder(keys), Vals: vals})
}

// formDecode is the WHATWG percent-decode of a form value after '+' is
// replaced by a space.
func formDecode(s string) string {
	s = strings.ReplaceAll(s, "+", " ")
	if !strings.Contains(s, "%") {
		return decodeUTF8([]byte(s))
	}
	out := make([]byte, 0, len(s))
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c == '%' && i+2 < len(s) && isHex(s[i+1]) && isHex(s[i+2]) {
			out = append(out, unhex(s[i+1])<<4|unhex(s[i+2]))
			i += 2
			continue
		}
		out = append(out, c)
	}
	return decodeUTF8(out)
}

// decodeUTF8 is the WHATWG Encoding standard's UTF-8 decode: each
// maximal sequence of bytes that cannot be a character's start becomes
// one U+FFFD (so %FF%FF is two, %E2%82 one).
func decodeUTF8(b []byte) string {
	if utf8.Valid(b) {
		return string(b)
	}
	var out strings.Builder
	need, seen := 0, 0
	var cp rune
	lower, upper := byte(0x80), byte(0xBF)
	for i := 0; i < len(b); {
		c := b[i]
		if need == 0 {
			i++
			switch {
			case c <= 0x7F:
				out.WriteByte(c)
			case c >= 0xC2 && c <= 0xDF:
				need, cp = 1, rune(c&0x1F)
			case c >= 0xE0 && c <= 0xEF:
				if c == 0xE0 {
					lower = 0xA0
				}
				if c == 0xED {
					upper = 0x9F
				}
				need, cp = 2, rune(c&0x0F)
			case c >= 0xF0 && c <= 0xF4:
				if c == 0xF0 {
					lower = 0x90
				}
				if c == 0xF4 {
					upper = 0x8F
				}
				need, cp = 3, rune(c&0x07)
			default:
				out.WriteRune(utf8.RuneError)
			}
			continue
		}
		if c < lower || c > upper {
			// The byte is read again as a start.
			need, seen, cp = 0, 0, 0
			lower, upper = 0x80, 0xBF
			out.WriteRune(utf8.RuneError)
			continue
		}
		i++
		lower, upper = 0x80, 0xBF
		cp = cp<<6 | rune(c&0x3F)
		seen++
		if seen == need {
			out.WriteRune(cp)
			need, seen, cp = 0, 0, 0
		}
	}
	if need != 0 {
		out.WriteRune(utf8.RuneError)
	}
	return out.String()
}

// answerText is a response body as fetch's Response.text() gives it: a
// leading byte order mark dropped, decoded as UTF-8.
func answerText(b []byte) string {
	if len(b) >= 3 && b[0] == 0xEF && b[1] == 0xBB && b[2] == 0xBF {
		b = b[3:]
	}
	return decodeUTF8(b)
}

func isHex(c byte) bool {
	return c >= '0' && c <= '9' || c >= 'a' && c <= 'f' || c >= 'A' && c <= 'F'
}

func unhex(c byte) byte {
	switch {
	case c >= '0' && c <= '9':
		return c - '0'
	case c >= 'a' && c <= 'f':
		return c - 'a' + 10
	}
	return c - 'A' + 10
}

// contextJSON writes a connection's context for a payload: {} for nil,
// as Hocuspocus's context starts; JSON.stringify's text otherwise. ok is
// false when encoding/json cannot write it (a channel, a func, a cycle):
// it is then {} too.
func contextJSON(ctx any) (b []byte, ok bool) {
	if ctx == nil {
		return emptyObject, true
	}
	if _, err := json.Marshal(ctx); err != nil {
		return emptyObject, false
	}
	return anyval.AppendStringify(nil, ctx), true
}

// field is one member of a payload, its value already JSON.
type field struct {
	name  string
	value []byte
}

// envelope writes {"event":event,"payload":{fields in order}}, the body
// Hocuspocus's extension sends (JSON.stringify({event, payload})).
func envelope(event Event, fields ...field) []byte {
	b := []byte(`{"event":`)
	b = anyval.AppendStringify(b, string(event))
	b = append(b, `,"payload":{`...)
	for i, f := range fields {
		if i > 0 {
			b = append(b, ',')
		}
		b = anyval.AppendStringify(b, f.name)
		b = append(b, ':')
		b = append(b, f.value...)
	}
	return append(b, "}}"...)
}

func jsonString(s string) []byte { return anyval.AppendStringify(nil, s) }

// changeBody is a change event's body.
func changeBody(docName string, document []byte, context []byte, req requestInfo) []byte {
	return envelope(Change,
		field{"document", document},
		field{"documentName", jsonString(docName)},
		field{"context", context},
		field{"requestHeaders", req.headers},
		field{"requestParameters", req.params})
}

// connectBody is a connect event's body.
func connectBody(docName string, req requestInfo) []byte {
	return envelope(Connect,
		field{"documentName", jsonString(docName)},
		field{"requestHeaders", req.headers},
		field{"requestParameters", req.params})
}

// createBody is a create event's body.
func createBody(docName string, req requestInfo) []byte {
	return envelope(Create,
		field{"documentName", jsonString(docName)},
		field{"requestHeaders", req.headers},
		field{"requestParameters", req.params})
}

// disconnectBody is a disconnect event's body.
func disconnectBody(docName string, context []byte, req requestInfo) []byte {
	return envelope(Disconnect,
		field{"documentName", jsonString(docName)},
		field{"requestHeaders", req.headers},
		field{"requestParameters", req.params},
		field{"context", context})
}

// updateBody is ygo's update event's body: the window's updates, merged,
// as base64 V1.
func updateBody(docName string, update []byte, context []byte, req requestInfo) []byte {
	return envelope(Update,
		field{"documentName", jsonString(docName)},
		field{"update", jsonString(base64.StdEncoding.EncodeToString(update))},
		field{"context", context},
		field{"requestHeaders", req.headers},
		field{"requestParameters", req.params})
}

// answerContext is what Hocuspocus adds to a connection's context from a
// connect answer: the answer spread into an object ({...context,
// ...answer}): an object's keys, an array's and a string's indexes,
// nothing for a number, a boolean, null or an empty answer.
func answerContext(answer any) map[string]any {
	out := map[string]any{}
	switch x := answer.(type) {
	case map[string]any:
		for k, v := range x {
			out[k] = v
		}
	case []any:
		for i, v := range x {
			out[itoa(i)] = v
		}
	case string:
		for i, u := range jsview.StringUnits(x) {
			s := u.(string)
			if s == "" {
				// The second unit of a pair: JavaScript holds it alone.
				continue
			}
			out[itoa(i)] = s
		}
	}
	return out
}

func itoa(i int) string {
	return string(anyval.AppendStringify(nil, float64(i)))
}
