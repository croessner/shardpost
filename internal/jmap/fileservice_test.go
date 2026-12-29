package jmap

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"shardpost/internal/model"
)

// TestFileService: a new message takes over a blob of the other server,
// fetched with the credentials of the user.
func TestFileService(t *testing.T) {
	status, paths := http.StatusOK, []string{}

	other := fileServer(t, &status, &paths)

	files, err := NewFileService(FileServiceOptions{Prefix: "sb-", SessionURL: other.URL + "/session", Timeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}

	s := newTestServer(t, func(o *Options) { o.Files, o.Limits.MaxSizeUpload = files, 4096 })
	create := func(id string) string { return mailWithFile(t, s, id) }

	got := create("sb-one")
	if !strings.Contains(got, `"created":{"m"`) || len(paths) != 2 {
		t.Fatalf("%s %q", got, paths)
	}

	u, err := s.o.Store.User("test")
	if err != nil {
		t.Fatal(err)
	}

	id := between(got, `"blobId":"`, `"`)

	raw, err := u.(model.Blobs).ReadBlob(id, 1<<20, 0, -1)
	if err != nil || (!strings.Contains(string(raw), "agenda of the meeting") && !strings.Contains(string(raw), "YWdlbmRh")) {
		t.Fatalf("%s %v", raw, err)
	}

	checkFileFailures(t, create, &status, other.URL)
}

// TestFileServiceOff: without the service such an id names nothing.
func TestFileServiceOff(t *testing.T) {
	if got := mailWithFile(t, newTestServer(t), "sb-one"); !strings.Contains(got, `"blobNotFound"`) {
		t.Error(got)
	}
}

// checkFileFailures checks what a mail gets for files that cannot be had.
func checkFileFailures(t *testing.T, create func(string) string, status *int, origin string) {
	t.Helper()

	for id, want := range map[string]string{"sb-none": `"blobNotFound"`, "sb-large": `"tooLarge"`} {
		if got := create(id); !strings.Contains(got, want) {
			t.Errorf("%s: %s", id, got)
		}
	}

	for code, want := range map[int]string{401: `"blobNotFound"`, 403: `"blobNotFound"`, 302: `"serverFail"`, 503: `"serverFail"`} {
		*status = code

		if got := create("sb-one"); !strings.Contains(got, want) || strings.Contains(got, origin) {
			t.Errorf("%d: %s", code, got)
		}
	}
}

// mailWithFile creates a mail that attaches a blob and returns the answer.
func mailWithFile(t *testing.T, s *Server, id string) string {
	t.Helper()

	w := do(t, s, http.MethodPost, PathAPI, `{"using":["urn:ietf:params:jmap:core","urn:ietf:params:jmap:mail"],"methodCalls":[["Email/set",{"accountId":"test","create":{"m":{`+
		`"mailboxIds":{"`+draftsID(t, s)+`":true},"subject":"s","bodyStructure":{"type":"multipart/mixed","subParts":[{"partId":"t","type":"text/plain"},`+
		`{"blobId":"`+id+`","type":"text/plain","disposition":"attachment","name":"a.txt"}]},"bodyValues":{"t":{"value":"hi"}}}}},"0"]]}`)

	return w.Body.String()
}

// fileServer is another JMAP server with files. It answers downloads with
// status and notes what it is asked for.
func fileServer(t *testing.T, status *int, paths *[]string) *httptest.Server {
	t.Helper()

	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		*paths = append(*paths, r.URL.String())

		if u, p, ok := r.BasicAuth(); !ok || u != "test" || p != "secret" {
			t.Errorf("credentials %q", u)
		}

		switch {
		case r.URL.Path == "/session":
			// The origin is the one of the clients, and is not asked.
			_, _ = w.Write([]byte(`{"downloadUrl":"https://mail.example.org/dl/{accountId}/{blobId}/{name}?type={type}"}`))
		case *status != http.StatusOK:
			w.Header().Set("Location", "https://evil.example/")
			w.WriteHeader(*status)
		case r.URL.Path == "/dl/test/sb-one/file":
			_, _ = w.Write([]byte("agenda of the meeting"))
		case r.URL.Path == "/dl/test/sb-large/file":
			_, _ = w.Write(make([]byte, 5000))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(s.Close)

	return s
}

// between is what stands in s between a and b.
func between(s, a, b string) string {
	_, s, _ = strings.Cut(s, a)
	s, _, _ = strings.Cut(s, b)

	return s
}

// draftsID is the id of a mailbox of the test user.
func draftsID(t *testing.T, s *Server) string {
	t.Helper()

	u, err := s.o.Store.User("test")
	if err != nil {
		t.Fatal(err)
	}

	if err := u.EnsureMailbox(inboxName, nil); err != nil {
		t.Fatal(err)
	}

	return boxIDs(t, u)[inboxName]
}
