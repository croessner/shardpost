package jmap

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"shardpost/internal/model"
)

// FileService is another JMAP server whose blobs a new message may refer
// to: a front end joins both servers in one session, and a client sends
// the attachment of an event in a mail without downloading it first (RFC
// 8620 6 lets a blob be named anywhere in its account). Its blob ids
// begin with a prefix of their own. Every request there carries the
// credentials of the user who asked.
type FileService struct {
	prefix  string
	session *url.URL
	client  *http.Client
}

// FileServiceOptions configure a FileService.
type FileServiceOptions struct {
	// Prefix begins the ids of its blobs.
	Prefix string
	// SessionURL is its session resource. Only that origin is asked.
	SessionURL string
	TLS        *tls.Config
	Timeout    time.Duration
}

// maxFileSession bounds the session resource that is read.
const maxFileSession = 4 << 20

// errFileService is the answer to a client when the other server fails.
var errFileService = errors.New("the server that keeps the blob does not answer as expected")

// NewFileService returns the client of a file service.
func NewFileService(o FileServiceOptions) (*FileService, error) {
	u, err := url.Parse(o.SessionURL)
	if err != nil {
		return nil, fmt.Errorf("jmap.file_service.session_url: %w", err)
	}

	return &FileService{prefix: o.Prefix, session: u, client: &http.Client{
		Timeout:   o.Timeout,
		Transport: &http.Transport{TLSClientConfig: o.TLS, ForceAttemptHTTP2: true, MaxIdleConnsPerHost: 8, IdleConnTimeout: 90 * time.Second},
		// A redirect could carry the credentials elsewhere.
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}, nil
}

// serves reports whether a blob id is one of the service.
func (f *FileService) serves(id string) bool { return f != nil && strings.HasPrefix(id, f.prefix) }

// file reads a blob the user may read there: model.ErrNoBlob when there
// is none for them, errBlobTooLarge beyond limit.
func (f *FileService) file(ctx context.Context, authorization, account, id string, limit int64) ([]byte, error) {
	raw, err := f.get(ctx, authorization, f.session.RequestURI(), maxFileSession)
	if err != nil {
		if errors.Is(err, errBlobTooLarge) {
			err = errFileService
		}

		return nil, err
	}

	var doc struct {
		DownloadURL string `json:"downloadUrl"`
	}

	if json.Unmarshal(raw, &doc) != nil {
		return nil, errFileService
	}

	target, ok := pathOf(doc.DownloadURL)
	if !ok {
		return nil, errFileService
	}

	target = strings.NewReplacer("{accountId}", url.PathEscape(account), "{blobId}", url.PathEscape(id),
		"{name}", "file", "{type}", "application%2Foctet-stream").Replace(target)

	return f.get(ctx, authorization, target, limit)
}

// pathOf is the path and query of the URL template of a session. The
// origin it names is the one clients use, not the one asked here.
func pathOf(v string) (string, bool) {
	if _, rest, ok := strings.Cut(v, "://"); ok {
		i := strings.IndexByte(rest, '/')
		if i < 0 {
			return "", false
		}

		v = rest[i:]
	}

	return v, strings.HasPrefix(v, "/") && !strings.HasPrefix(v, "//") && !strings.ContainsAny(v, "#\\\r\n ")
}

func (f *FileService) get(ctx context.Context, authorization, target string, limit int64) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, f.session.Scheme+"://"+f.session.Host+target, http.NoBody)
	if err != nil {
		return nil, errFileService
	}

	req.Header.Set("Authorization", authorization)
	req.Header.Set("User-Agent", "shardpost")

	resp, err := f.client.Do(req)
	if err != nil {
		return nil, errFileService // the error quotes the URL
	}
	defer func() { _ = resp.Body.Close() }()

	switch resp.StatusCode {
	case http.StatusOK:
	case http.StatusNotFound, http.StatusUnauthorized, http.StatusForbidden:
		// A login that is not good for the other server has no blobs
		// there.
		return nil, model.ErrNoBlob
	default:
		return nil, errFileService
	}

	raw, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))

	switch {
	case err != nil:
		return nil, errFileService
	case int64(len(raw)) > limit:
		return nil, errBlobTooLarge
	}

	return raw, nil
}

// serviceBlob is the content of a blob of the file service. Its ids are
// good in the personal account only: the credentials are the user's, not
// those of the owner of a shared account.
func serviceBlob(sess *session, id string, limit int64) ([]byte, error) {
	if sess.accountID() != sess.personalID() || sess.authorization == "" {
		return nil, model.ErrNoBlob
	}

	if limit <= 0 {
		limit = sess.limits.MaxSizeUpload
	}

	ctx := sess.ctx
	if ctx == nil {
		ctx = context.Background()
	}

	return sess.srv.o.Files.file(ctx, sess.authorization, sess.personalID(), id, limit)
}
