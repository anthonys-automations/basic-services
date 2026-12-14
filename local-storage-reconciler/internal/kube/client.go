// Package kube builds the API client for a short-lived, fail-closed job.
package kube

import (
	"net/http"
	"time"

	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
)

// CallTimeout bounds every API request.
const CallTimeout = 10 * time.Second

// NewClient returns a typed client for base (rest.InClusterConfig in the
// command). The copy it configures:
//   - times out every request after CallTimeout;
//   - never honours Retry-After. client-go would otherwise resend a throttled
//     or 5xx DELETE up to ten times; a failed mutation must instead end the pass
//     so the next CronJob run starts again from observation;
//   - drops server warnings instead of printing them.
func NewClient(base *rest.Config) (kubernetes.Interface, error) {
	cfg := rest.CopyConfig(base)
	cfg.Timeout = CallTimeout
	cfg.UserAgent = "local-storage-reconciler"
	cfg.WarningHandler = rest.NoWarnings{}
	cfg.Wrap(func(rt http.RoundTripper) http.RoundTripper { return noRetryAfter{rt} })
	return kubernetes.NewForConfig(cfg)
}

type noRetryAfter struct{ next http.RoundTripper }

func (t noRetryAfter) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := t.next.RoundTrip(req)
	if resp != nil {
		resp.Header.Del("Retry-After")
	}
	return resp, err
}
