// Package s3listtest is an S3 for tests that answers listings in the XML
// real S3 sends (#2610). The in-process emulator can't show how a listing
// reads a key XML 1.0 can't carry: it puts U+FFFD in place of a control
// character, with no error, and sends a CR as a character reference, which
// the SDK reads back as a CR. S3 sends both as they are, so the SDK's XML
// decoder refuses a page that holds a control character such as U+0001, and
// reads a CR as an LF. Server sends them as S3 does, and encodes the keys
// of a listing that asks for them URL-encoded, so a test drives the SDK's
// own decoder.
package s3listtest

import (
	"cmp"
	"encoding/base64"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
)

// Object is an object Server lists.
type Object struct {
	Key          string
	Size         int64
	LastModified time.Time // the zero time is listed as 2026-01-01
	StorageClass string    // "" is STANDARD
}

// Upload is an open multipart upload Server lists.
type Upload struct {
	Key       string
	UploadID  string
	Initiated time.Time // the zero time is listed as 2026-01-01
}

// Server answers ListObjectsV2 and ListMultipartUploads of one bucket, its
// objects and its open multipart uploads, as S3 does: in key order (by
// byte), under the request's prefix, with its delimiter, markers and page
// size (1000 at most). Any other request is answered 501.
type Server struct {
	objects []Object
	uploads []Upload
	srv     *httptest.Server

	mu       sync.Mutex
	requests []url.Values
}

// NewServer starts a Server of objects and uploads, which t stops.
func NewServer(t testing.TB, objects []Object, uploads []Upload) *Server {
	t.Helper()
	s := &Server{objects: slices.Clone(objects), uploads: slices.Clone(uploads)}
	slices.SortFunc(s.objects, func(a, b Object) int { return strings.Compare(a.Key, b.Key) })
	slices.SortFunc(s.uploads, func(a, b Upload) int {
		return cmp.Or(strings.Compare(a.Key, b.Key), strings.Compare(a.UploadID, b.UploadID))
	})
	s.srv = httptest.NewServer(http.HandlerFunc(s.serve))
	t.Cleanup(s.srv.Close)
	return s
}

// Keys returns an Object of each key, of size 1.
func Keys(keys ...string) []Object {
	objs := make([]Object, len(keys))
	for i, k := range keys {
		objs[i] = Object{Key: k, Size: 1}
	}
	return objs
}

// Client returns an S3 client of s, which makes each request once.
func (s *Server) Client() *s3.Client {
	return s3.NewFromConfig(aws.Config{Region: "us-east-1", BaseEndpoint: aws.String(s.srv.URL),
		Credentials: credentials.NewStaticCredentialsProvider("test", "test", ""), RetryMaxAttempts: 1},
		func(o *s3.Options) { o.UsePathStyle = true })
}

// Requests returns the query of each listing s was asked for, in order.
func (s *Server) Requests() []url.Values {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.requests)
}

func (s *Server) serve(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	s.mu.Lock()
	s.requests = append(s.requests, q)
	s.mu.Unlock()
	w.Header().Set("Content-Type", "application/xml")
	switch {
	case r.Method == http.MethodGet && q.Get("list-type") == "2":
		_, _ = w.Write([]byte(s.listObjects(q))) // nosemgrep: go.lang.security.audit.xss.no-direct-write-to-responsewriter.no-direct-write-to-responsewriter -- test helper: S3's XML listing, not HTML
	case r.Method == http.MethodGet && q.Has("uploads"):
		_, _ = w.Write([]byte(s.listUploads(q))) // nosemgrep: go.lang.security.audit.xss.no-direct-write-to-responsewriter.no-direct-write-to-responsewriter -- test helper: S3's XML listing, not HTML
	default:
		w.WriteHeader(http.StatusNotImplemented)
		_, _ = fmt.Fprint(w, `<?xml version="1.0" encoding="UTF-8"?><Error><Code>NotImplemented</Code>`+
			`<Message>s3listtest serves listings only</Message></Error>`)
	}
}

// pageSize is a request's max-keys or max-uploads, 1000 at most.
func pageSize(v string) int {
	n, err := strconv.Atoi(v)
	if err != nil || n < 0 || n > 1000 {
		return 1000
	}
	return n
}

// rollUp returns the common prefix key is listed under, with delimiter,
// below prefix, and whether it is one.
func rollUp(key, prefix, delimiter string) (string, bool) {
	if delimiter == "" {
		return "", false
	}
	i := strings.Index(key[len(prefix):], delimiter)
	if i < 0 {
		return "", false
	}
	return key[:len(prefix)+i+len(delimiter)], true
}

func (s *Server) listObjects(q url.Values) string {
	prefix, delimiter, after := q.Get("prefix"), q.Get("delimiter"), q.Get("start-after")
	if t := q.Get("continuation-token"); t != "" {
		b, _ := base64.StdEncoding.DecodeString(t)
		after = max(after, string(b))
	}
	w := writer{encoded: q.Get("encoding-type") == "url"}
	limit := pageSize(q.Get("max-keys"))
	var contents, prefixes strings.Builder
	n, last, truncated := 0, "", false
	for _, o := range s.objects {
		if !strings.HasPrefix(o.Key, prefix) || o.Key <= after {
			continue
		}
		cp, rolled := rollUp(o.Key, prefix, delimiter)
		if rolled && cp <= after {
			continue
		}
		if rolled && cp == last {
			continue
		}
		if n == limit {
			truncated = true
			break
		}
		n++
		if rolled {
			last = cp
			prefixes.WriteString("<CommonPrefixes>" + w.el("Prefix", cp) + "</CommonPrefixes>")
			continue
		}
		last = o.Key
		contents.WriteString("<Contents>" + w.el("Key", o.Key) + "<LastModified>" + stamp(o.LastModified) + "</LastModified>" +
			`<ETag>"0"</ETag><Size>` + strconv.FormatInt(o.Size, 10) + "</Size>" +
			"<StorageClass>" + cmp.Or(o.StorageClass, "STANDARD") + "</StorageClass></Contents>")
	}
	var b strings.Builder
	b.WriteString(`<?xml version="1.0" encoding="UTF-8"?><ListBucketResult><Name>bucket</Name>`)
	b.WriteString(w.el("Prefix", prefix))
	if delimiter != "" {
		b.WriteString(w.el("Delimiter", delimiter))
	}
	if sa := q.Get("start-after"); sa != "" {
		b.WriteString(w.el("StartAfter", sa))
	}
	if w.encoded {
		b.WriteString("<EncodingType>url</EncodingType>")
	}
	fmt.Fprintf(&b, "<KeyCount>%d</KeyCount><MaxKeys>%d</MaxKeys><IsTruncated>%t</IsTruncated>", n, limit, truncated)
	if truncated {
		b.WriteString("<NextContinuationToken>" + base64.StdEncoding.EncodeToString([]byte(last)) + "</NextContinuationToken>")
	}
	b.WriteString(contents.String() + prefixes.String() + "</ListBucketResult>")
	return b.String()
}

func (s *Server) listUploads(q url.Values) string {
	prefix, delimiter := q.Get("prefix"), q.Get("delimiter")
	keyMarker, idMarker := q.Get("key-marker"), q.Get("upload-id-marker")
	w := writer{encoded: q.Get("encoding-type") == "url"}
	limit := pageSize(q.Get("max-uploads"))
	var ups, prefixes strings.Builder
	n, truncated := 0, false
	var last Upload
	lastPrefix := ""
	for _, u := range s.uploads {
		if !strings.HasPrefix(u.Key, prefix) || u.Key < keyMarker ||
			u.Key == keyMarker && (idMarker == "" || u.UploadID <= idMarker) {
			continue
		}
		cp, rolled := rollUp(u.Key, prefix, delimiter)
		if rolled && cp == lastPrefix {
			continue
		}
		if n == limit {
			truncated = true
			break
		}
		n++
		if rolled {
			lastPrefix = cp
			prefixes.WriteString("<CommonPrefixes>" + w.el("Prefix", cp) + "</CommonPrefixes>")
			continue
		}
		last = u
		ups.WriteString("<Upload>" + w.el("Key", u.Key) + "<UploadId>" + u.UploadID + "</UploadId>" +
			"<Initiated>" + stamp(u.Initiated) + "</Initiated><StorageClass>STANDARD</StorageClass></Upload>")
	}
	var b strings.Builder
	b.WriteString(`<?xml version="1.0" encoding="UTF-8"?><ListMultipartUploadsResult><Bucket>bucket</Bucket>`)
	b.WriteString(w.el("KeyMarker", keyMarker) + "<UploadIdMarker>" + idMarker + "</UploadIdMarker>")
	if truncated {
		b.WriteString(w.el("NextKeyMarker", last.Key) + "<NextUploadIdMarker>" + last.UploadID + "</NextUploadIdMarker>")
	}
	b.WriteString(w.el("Prefix", prefix))
	if delimiter != "" {
		b.WriteString(w.el("Delimiter", delimiter))
	}
	if w.encoded {
		b.WriteString("<EncodingType>url</EncodingType>")
	}
	fmt.Fprintf(&b, "<MaxUploads>%d</MaxUploads><IsTruncated>%t</IsTruncated>", limit, truncated)
	b.WriteString(ups.String() + prefixes.String() + "</ListMultipartUploadsResult>")
	return b.String()
}

// stamp is t as S3 lists it, the zero time as 2026-01-01.
func stamp(t time.Time) string {
	if t.IsZero() {
		t = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	}
	return t.UTC().Format("2006-01-02T15:04:05.000Z")
}

// writer writes an element of a listing that carries a key, as S3 does:
// URL-encoded when the listing asks so, a space as "+", and otherwise as the
// key is, with only the characters XML marks up escaped. A control character
// or a CR is written as it is, as S3 writes it.
type writer struct{ encoded bool }

func (w writer) el(name, v string) string {
	if w.encoded {
		v = url.QueryEscape(v)
	} else {
		v = strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;").Replace(v)
	}
	return "<" + name + ">" + v + "</" + name + ">"
}
