package awslagos

import (
	"regexp"
	"strings"

	"github.com/komolos-io/komolos-agent/internal/ui"
)

type kind int

const (
	other       kind = iota
	notAccepted      // the login is not valid here: signed out, or the region is off
	notAllowed       // signed in, without the right to read this
	notActive        // the account itself is not finished or is suspended
	offline
	clock
)

type fault struct {
	kind kind
	code string
	raw  string
}

var awsError = regexp.MustCompile(`An error occurred \(([A-Za-z0-9.]+)\) when calling the \w+ operation[^:]*: ?(.*)`)

// classify sorts what the aws command line said into what to do about it.
func classify(err error) fault {
	raw := strings.TrimSpace(err.Error())
	f := fault{raw: raw}
	low := strings.ToLower(raw)
	if m := awsError.FindStringSubmatch(raw); m != nil {
		f.code = strings.TrimPrefix(m[1], "Client.")
		switch f.code {
		case "RequestExpired", "RequestTimeTooSkewed", "SignatureDoesNotMatch":
			if strings.Contains(low, "signature expired") || strings.Contains(low, "not yet current") || f.code != "SignatureDoesNotMatch" {
				f.kind = clock
				return f
			}
			f.kind = notAccepted
		case "AuthFailure", "InvalidClientTokenId", "UnrecognizedClientException", "ExpiredToken", "ExpiredTokenException", "InvalidToken":
			f.kind = notAccepted
		case "UnauthorizedOperation", "AccessDenied", "AccessDeniedException":
			f.kind = notAllowed
		case "OptInRequired", "PendingVerification", "Blocked", "SubscriptionRequiredException":
			f.kind = notActive
		}
		return f
	}
	for _, w := range []string{"could not connect to the endpoint", "connect timeout", "read timeout", "timed out", "failed to connect to proxy", "ssl validation failed", "name resolution", "connection was closed"} {
		if strings.Contains(low, w) {
			f.kind = offline
			return f
		}
	}
	for _, w := range []string{"unable to locate credentials", "partial credentials", "could not be found", "sso", "expired", "refresh failed", "aws login", "credentials"} {
		if strings.Contains(low, w) {
			f.kind = notAccepted
			return f
		}
	}
	return f
}

// check is a fault on something that must be known before a move.
func (f fault) check(right string) Check {
	var c Check
	switch f.kind {
	case notAllowed:
		c = fail("This login may not look at this.", "Ask an admin of the AWS account to allow it: "+right)
	case notActive:
		c = fail("AWS has not finished setting this account up, or has paused it.", "Sign in at https://console.aws.amazon.com and finish what it asks for, usually a payment card or a phone check.")
	case offline:
		c = fail("AWS in Cape Town did not answer.", "Check the internet connection, then check again.")
	case clock:
		c = fail("AWS refused the login because this machine's clock is wrong.", "Set the clock, then check again.")
	case notAccepted:
		c = fail("The login stopped working part way.", "Sign in to AWS again, then check again.")
	default:
		c = fail("AWS gave an answer komolos does not know.", firstLine(f.raw))
	}
	c.Raw = f.raw
	return c
}

// soft is a fault on something worth knowing that does not stop a move.
func (f fault) soft(right string) Check {
	c := f.check(right)
	if f.kind == notAllowed {
		c.Value = "Not checked: this login may not look at it."
		c.State, c.Mark = "warn", ui.Warn
	}
	return c
}

func firstLine(s string) string {
	s, _, _ = strings.Cut(strings.TrimSpace(s), "\n")
	return s
}
