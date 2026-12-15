package backupdest

import (
	"regexp"
	"strings"
)

// Errors leave this package without URL query strings or user info.
//
// net/http quotes the full request URL in a transport error, and backends
// make requests to pre-authenticated URLs of their own: OneDrive upload
// sessions (tempauth=...), Drive resumable sessions (upload_id=...), a DAV
// server redirecting a download to a pre-signed object URL. The panel turns
// these errors into schedule status (shown to viewers and MCP tokens), audit
// entries and webhook messages, none of which may carry a credential.

var urlInText = regexp.MustCompile(`[A-Za-z][A-Za-z0-9+.-]*://[^\s"'<>]+`)

// redactURLs strips user info, queries and fragments from every URL in s.
func redactURLs(s string) string {
	return urlInText.ReplaceAllStringFunc(s, func(u string) string {
		scheme, rest, _ := strings.Cut(u, "://")
		end := strings.IndexAny(rest, "/?#")
		if end < 0 {
			end = len(rest)
		}
		if at := strings.LastIndex(rest[:end], "@"); at >= 0 {
			rest = rest[at+1:]
		}
		if i := strings.IndexAny(rest, "?#"); i >= 0 {
			rest = rest[:i+1] + "…"
		}
		return scheme + "://" + rest
	})
}

// redactedError keeps the chain (errors.Is/As still work) but prints the
// redacted text.
type redactedError struct {
	msg string
	err error
}

func (e *redactedError) Error() string { return e.msg }
func (e *redactedError) Unwrap() error { return e.err }

func clean(err error) error {
	if err == nil {
		return nil
	}
	if _, ok := err.(*redactedError); ok {
		return err
	}
	msg := err.Error()
	if red := redactURLs(msg); red != msg {
		return &redactedError{msg: red, err: err}
	}
	return err
}
