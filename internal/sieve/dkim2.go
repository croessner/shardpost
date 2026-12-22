package sieve

import (
	"bytes"
	"strings"
)

// DKIM2Removed reports that the message arrived with a DKIM2-Signature or
// Message-Instance field and that the script's version has neither. The
// relay's forwarder may send a redirect without DKIM2 only when none of
// these fields arrived, and it sees only the redirected message, so such
// a redirect must not leave.
func DKIM2Removed(received, sent []byte) bool {
	return hasDKIM2(received) && !hasDKIM2(sent)
}

// hasDKIM2 scans the header section line by line; a line that is no field
// does not end it.
func hasDKIM2(msg []byte) bool {
	for len(msg) > 0 {
		line, rest, _ := bytes.Cut(msg, []byte("\n"))
		msg = rest

		line = bytes.TrimSuffix(line, []byte("\r"))
		if len(line) == 0 {
			return false
		}

		name, _, ok := bytes.Cut(line, []byte(":"))
		if !ok {
			continue
		}

		switch strings.ToLower(string(bytes.TrimRight(name, " \t"))) {
		case "dkim2-signature", "message-instance":
			return true
		}
	}

	return false
}
