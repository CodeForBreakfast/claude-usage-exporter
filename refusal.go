package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"strconv"
	"time"
)

const longestRequestedWait = 24 * time.Hour

type httpStatusError int

func (e httpStatusError) Error() string { return fmt.Sprintf("HTTP %d", int(e)) }

// httpRefusal is a reply that did not grant the request. It holds no text from
// the reply's body, which may repeat a credential.
type httpRefusal struct {
	httpStatusError
	refusedBy  string
	retryAfter time.Duration
}

func (r httpRefusal) Unwrap() error { return r.httpStatusError }

// readRefusal also gives the start of the reply's body.
func readRefusal(resp *http.Response) (httpRefusal, []byte) {
	// Without a readable body, the status and headers still describe the refusal.
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	return httpRefusal{
		httpStatusError: httpStatusError(resp.StatusCode),
		refusedBy:       describeRefuser(resp.Header, body),
		retryAfter:      parseRetryAfter(resp.Header.Get("Retry-After")),
	}, body
}

func describeRefuser(header http.Header, body []byte) string {
	mediaType, _, _ := mime.ParseMediaType(header.Get("Content-Type"))
	switch {
	case header.Get("Cf-Mitigated") == "challenge":
		return "refused by a Cloudflare challenge in front of the service"
	case isCloudflareError(body):
		return "refused by a Cloudflare error in front of the service"
	case mediaType == "application/json":
		return "refused by the service itself"
	default:
		return "refused with neither a Cloudflare challenge nor a JSON reply"
	}
}

// isCloudflareError follows the response fields in
// https://developers.cloudflare.com/fundamentals/reference/error-responses/.
func isCloudflareError(body []byte) bool {
	var reply struct {
		CloudflareError bool `json:"cloudflare_error"`
	}
	return json.Unmarshal(body, &reply) == nil && reply.CloudflareError
}

// parseRetryAfter gives zero when the header asks for no wait.
func parseRetryAfter(value string) time.Duration {
	if seconds, err := strconv.ParseInt(value, 10, 64); err == nil {
		seconds = min(max(seconds, 0), int64(longestRequestedWait/time.Second))
		return time.Duration(seconds) * time.Second
	}
	if at, err := http.ParseTime(value); err == nil {
		return min(max(time.Until(at), 0), longestRequestedWait)
	}
	return 0
}

func requestedWait(err error) time.Duration {
	var refusal httpRefusal
	if errors.As(err, &refusal) {
		return refusal.retryAfter
	}
	return 0
}

// describePollFailure adds who refused the poll, where the service or
// something in front of it did.
func describePollFailure(err error) string {
	var refusal httpRefusal
	if errors.As(err, &refusal) {
		return fmt.Sprintf("%v, %s", err, refusal.refusedBy)
	}
	return err.Error()
}
