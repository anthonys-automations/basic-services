package reconciler

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"

	"github.com/anthonys-automations/basic-services/local-storage-reconciler/internal/kube"
)

// apiServer is a minimal Kubernetes API over HTTP so the real client-go
// transport, error decoding and retry logic are exercised.
type apiServer struct {
	t        *testing.T
	mu       sync.Mutex
	objects  map[string]runtime.Object
	override map[string]http.HandlerFunc // by "METHOD path"
	requests []string
	bodies   [][]byte
	headers  []http.Header
}

func objectPath(obj runtime.Object) string {
	switch o := obj.(type) {
	case *appsv1.StatefulSet:
		return "/apis/apps/v1/namespaces/" + o.Namespace + "/statefulsets/" + o.Name
	case *corev1.Pod:
		return "/api/v1/namespaces/" + o.Namespace + "/pods/" + o.Name
	case *corev1.PersistentVolumeClaim:
		return "/api/v1/namespaces/" + o.Namespace + "/persistentvolumeclaims/" + o.Name
	case *corev1.PersistentVolume:
		return "/api/v1/persistentvolumes/" + o.Name
	case *corev1.Node:
		return "/api/v1/nodes/" + o.Name
	}
	panic("unsupported object")
}

func newAPIServer(t *testing.T, w *world) (*apiServer, *httptest.Server) {
	s := &apiServer{t: t, objects: map[string]runtime.Object{}, override: map[string]http.HandlerFunc{}}
	for _, obj := range w.objects() {
		s.objects[objectPath(obj)] = obj
	}
	srv := httptest.NewServer(s)
	t.Cleanup(srv.Close)
	return s, srv
}

func (s *apiServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	s.mu.Lock()
	// client-go adds only the per-request timeout; anything else (a
	// selector, a watch, a dry run) is a request this job must never send.
	if r.URL.RawQuery != "timeout=10s" {
		s.t.Errorf("%s %s has query %q", r.Method, r.URL.Path, r.URL.RawQuery)
	}
	s.requests = append(s.requests, r.Method+" "+r.URL.Path)
	s.bodies = append(s.bodies, body)
	s.headers = append(s.headers, r.Header.Clone())
	override, obj := s.override[r.Method+" "+r.URL.Path], s.objects[r.URL.Path]
	s.mu.Unlock()

	if override != nil {
		override(w, r)
		return
	}
	parts := strings.Split(r.URL.Path, "/")
	resource, name := parts[len(parts)-2], parts[len(parts)-1]
	group := ""
	if resource == "statefulsets" {
		group = "apps"
	}
	switch {
	case r.Method == http.MethodGet && obj == nil:
		writeStatus(w, apierrors.NewNotFound(schema.GroupResource{Group: group, Resource: resource}, name).ErrStatus)
	case r.Method == http.MethodGet:
		data, err := runtime.Encode(scheme.Codecs.LegacyCodec(appsv1.SchemeGroupVersion, corev1.SchemeGroupVersion), obj)
		if err != nil {
			s.t.Errorf("encode: %v", err)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(data)
	case r.Method == http.MethodDelete:
		writeStatus(w, metav1.Status{Status: metav1.StatusSuccess, Code: http.StatusOK})
	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

func writeStatus(w http.ResponseWriter, st metav1.Status) {
	st.Kind, st.APIVersion = "Status", "v1"
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(int(st.Code))
	_ = json.NewEncoder(w).Encode(st)
}

func (s *apiServer) methods(method string) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []string
	for _, r := range s.requests {
		if strings.HasPrefix(r, method+" ") {
			out = append(out, r)
		}
	}
	return out
}

func runOverHTTP(t *testing.T, srv *httptest.Server, callTimeout time.Duration) (int, string, time.Duration) {
	t.Helper()
	client, err := kube.NewClient(&rest.Config{Host: srv.URL, BearerToken: "secret-test-token", QPS: -1})
	if err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	r := New(client, testConfig(false, false), slog.New(slog.NewJSONHandler(&buf, nil)), time.Now, "c")
	if callTimeout > 0 {
		r.callTimeout = callTimeout
	}
	start := time.Now()
	code := r.Run(context.Background())
	return code, buf.String(), time.Since(start)
}

func TestRealClientLiveReplacement(t *testing.T) {
	w := newWorld(2)
	w.loseNode(1, false)
	api, srv := newAPIServer(t, w)

	code, logs, _ := runOverHTTP(t, srv, 0)
	if code != 0 {
		t.Fatalf("exit code = %d\n%s", code, logs)
	}
	observe := []string{
		"GET /apis/apps/v1/namespaces/monitoring/statefulsets/prometheus-prometheus",
		"GET /api/v1/namespaces/monitoring/persistentvolumeclaims/data-prometheus-prometheus-0",
		"GET /api/v1/namespaces/monitoring/pods/prometheus-prometheus-0",
		"GET /api/v1/persistentvolumes/pv-0",
		"GET /api/v1/nodes/node-0",
		"GET /api/v1/namespaces/monitoring/persistentvolumeclaims/data-prometheus-prometheus-1",
		"GET /api/v1/namespaces/monitoring/pods/prometheus-prometheus-1",
		"GET /api/v1/persistentvolumes/pv-1",
		"GET /api/v1/nodes/node-1",
	}
	want := slices.Concat(observe, observe, []string{
		"DELETE /api/v1/namespaces/monitoring/persistentvolumeclaims/data-prometheus-prometheus-1",
		"GET /api/v1/namespaces/monitoring/pods/prometheus-prometheus-1",
		"DELETE /api/v1/namespaces/monitoring/pods/prometheus-prometheus-1",
	})
	if !slices.Equal(api.requests, want) {
		t.Fatalf("requests:\n got %q\nwant %q", api.requests, want)
	}

	var preconditions []string
	for i, req := range api.requests {
		h := api.headers[i]
		if h.Get("Authorization") != "Bearer secret-test-token" || !strings.HasPrefix(h.Get("User-Agent"), "local-storage-reconciler") {
			t.Errorf("%s sent Authorization %q, User-Agent %q", req, h.Get("Authorization"), h.Get("User-Agent"))
		}
		if !strings.HasPrefix(req, "DELETE ") {
			continue
		}
		var opts metav1.DeleteOptions
		if _, _, err := scheme.Codecs.UniversalDeserializer().Decode(api.bodies[i], nil, &opts); err != nil {
			t.Fatalf("%s body %q: %v", req, api.bodies[i], err)
		}
		if opts.Preconditions == nil || opts.Preconditions.UID == nil || opts.Preconditions.ResourceVersion == nil ||
			opts.GracePeriodSeconds != nil || opts.PropagationPolicy != nil || len(opts.DryRun) != 0 {
			t.Fatalf("%s options = %s", req, api.bodies[i])
		}
		preconditions = append(preconditions, string(*opts.Preconditions.UID)+"@"+*opts.Preconditions.ResourceVersion)
	}
	if want := []string{"claim-uid-1@11", "pending-pod-uid-1@17"}; !slices.Equal(preconditions, want) {
		t.Errorf("preconditions = %q, want %q", preconditions, want)
	}
	if strings.Contains(logs, "secret-test-token") {
		t.Errorf("token logged:\n%s", logs)
	}
}

func TestRealClientFailsClosed(t *testing.T) {
	const (
		nodePath = "/api/v1/nodes/node-1"
		pvcPath  = "/api/v1/namespaces/monitoring/persistentvolumeclaims/data-prometheus-prometheus-1"
		pvPath   = "/api/v1/persistentvolumes/pv-1"
		podPath  = "/api/v1/namespaces/monitoring/pods/prometheus-prometheus-1"
	)
	tests := []struct {
		name        string
		route       string
		handler     http.HandlerFunc
		callTimeout time.Duration
		wantClass   string
		wantDeletes int
		wantRoute   int // requests the route must have received
	}{
		{name: "plain-text 404 is not node loss", route: "GET " + nodePath,
			handler: func(w http.ResponseWriter, _ *http.Request) {
				http.Error(w, "404 page not found", http.StatusNotFound)
			}, wantClass: "unexpected_response", wantRoute: 1},
		{name: "Kubernetes 404 about another object", route: "GET " + nodePath,
			handler: func(w http.ResponseWriter, _ *http.Request) {
				writeStatus(w, apierrors.NewNotFound(schema.GroupResource{Resource: "nodes"}, "node-2").ErrStatus)
			}, wantClass: "not_found", wantRoute: 1},
		{name: "unavailable GET is not retried", route: "GET " + nodePath,
			handler: func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Retry-After", "1")
				writeStatus(w, apierrors.NewServiceUnavailable("starting").ErrStatus)
			}, wantClass: "server_error", wantRoute: 1},
		{name: "throttled claim delete is sent once", route: "DELETE " + pvcPath,
			handler: func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Retry-After", "1")
				writeStatus(w, apierrors.NewTooManyRequests("slow down", 1).ErrStatus)
			}, wantClass: "throttled", wantDeletes: 1, wantRoute: 1},
		{name: "failed pod delete is sent once", route: "DELETE " + podPath,
			handler: func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Retry-After", "1")
				writeStatus(w, apierrors.NewInternalError(io.ErrUnexpectedEOF).ErrStatus)
			}, wantClass: "server_error", wantDeletes: 2, wantRoute: 1},
		{name: "hanging GET times out", route: "GET " + podPath, callTimeout: 100 * time.Millisecond,
			handler:   func(_ http.ResponseWriter, r *http.Request) { <-r.Context().Done() },
			wantClass: "timeout", wantRoute: 1},
		{name: "HTML instead of an object", route: "GET " + pvPath,
			handler: func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "text/html")
				_, _ = io.WriteString(w, "<html>login</html>")
			}, wantRoute: 1},
		{name: "object with another name", route: "GET " + pvPath,
			handler: func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, `{"apiVersion":"v1","kind":"PersistentVolume","metadata":{"name":"pv-9","uid":"x"}}`)
			}, wantClass: "malformed_response", wantRoute: 1},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			w := newWorld(2)
			w.loseNode(1, false)
			api, srv := newAPIServer(t, w)
			api.override[tc.route] = tc.handler

			code, logs, elapsed := runOverHTTP(t, srv, tc.callTimeout)
			if code != 1 {
				t.Fatalf("exit code = %d, want 1\n%s", code, logs)
			}
			if elapsed > 900*time.Millisecond {
				t.Errorf("pass took %s; a Retry-After or timeout was not honoured as a failure", elapsed)
			}
			if got := len(api.methods("DELETE")); got != tc.wantDeletes {
				t.Errorf("DELETE requests = %d, want %d: %q", got, tc.wantDeletes, api.requests)
			}
			hits := 0
			for _, r := range api.requests {
				if r == tc.route {
					hits++
				}
			}
			if hits != tc.wantRoute {
				t.Errorf("%s requested %d times, want %d: %q", tc.route, hits, tc.wantRoute, api.requests)
			}
			if tc.wantClass != "" && !strings.Contains(logs, `"class":"`+tc.wantClass+`"`) && !strings.Contains(logs, `"result":"`+tc.wantClass+`"`) {
				t.Errorf("logs do not report %s:\n%s", tc.wantClass, logs)
			}
		})
	}
}
