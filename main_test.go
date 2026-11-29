package main

import (
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

const testToken = "0123456789abcdef0123456789abcdef"

// captureLog collects what the agent writes to its log until the test ends.
func captureLog(t *testing.T) *strings.Builder {
	t.Helper()
	out := &strings.Builder{}
	before := log.Writer()
	log.SetOutput(out)
	t.Cleanup(func() { log.SetOutput(before) })
	return out
}

// Someone calling without the token shows in the log, once and not once a try,
// and nothing they sent is written down.
func TestRefusedRequestsAreLoggedWithoutFillingTheLog(t *testing.T) {
	out := captureLog(t)
	handler := newHandler(testToken, "/nonexistent.sock")
	for i := range 50 {
		r := httptest.NewRequest("GET", "/guessed-path", nil)
		r.RemoteAddr = "192.0.2.7:4000"
		if i%2 == 0 {
			r.Header.Set("Authorization", "Bearer guessed-token")
		}
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		if w.Code != http.StatusUnauthorized {
			t.Fatalf("a request without the token = %d, want 401", w.Code)
		}
	}
	got := out.String()
	if n := strings.Count(got, "refused a request"); n != 1 {
		t.Errorf("50 refusals in a moment wrote %d lines, want 1:\n%s", n, got)
	}
	if !strings.Contains(got, "from 192.0.2.7\n") {
		t.Errorf("the line does not say who called:\n%s", got)
	}
	if strings.Contains(got, "guessed") {
		t.Errorf("the log repeats what the caller sent:\n%s", got)
	}
}

// A minute later the next one is written, with how many were left out.
func TestTheNextRefusalLineCountsTheOnesLeftOut(t *testing.T) {
	out := captureLog(t)
	l := &refusalLog{}
	start := time.Now()
	for i := range 4 {
		l.note("192.0.2.7:4000", start.Add(time.Duration(i)*time.Second))
	}
	l.note("[2001:db8::1]:4000", start.Add(refusalEvery))
	l.note("192.0.2.7:4000", start.Add(3*refusalEvery))
	got := out.String()
	if n := strings.Count(got, "refused a request"); n != 3 {
		t.Fatalf("wrote %d lines, want 3:\n%s", n, got)
	}
	if !strings.Contains(got, "from 2001:db8::1 (3 more refused since the last line)") {
		t.Errorf("the second line does not count the three left out:\n%s", got)
	}
	if !strings.HasSuffix(got, "from 192.0.2.7\n") {
		t.Errorf("the third line carries an old count:\n%s", got)
	}
}

// fakeDocker stands in for the Docker socket and remembers every request that
// reached it. The allowlist's promise is about what gets through to the
// daemon, so that is what these tests look at — a 404 from the agent means
// nothing if the request was forwarded anyway.
type fakeDocker struct {
	mu   sync.Mutex
	hits []*http.Request
	// answers, by path, what the daemon says; anything else gets {}.
	answers map[string]string
}

func (f *fakeDocker) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	f.hits = append(f.hits, r)
	answer, ok := f.answers[r.URL.Path]
	f.mu.Unlock()
	if !ok {
		answer = `{}`
	}
	w.Header().Set("Content-Type", "application/json")
	w.Write([]byte(answer))
}

func (f *fakeDocker) answer(path, body string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.answers == nil {
		f.answers = map[string]string{}
	}
	f.answers[path] = body
}

func (f *fakeDocker) received() []*http.Request {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]*http.Request(nil), f.hits...)
}

// newAgent starts a fake Docker daemon on a Unix socket and the agent in
// front of it.
func newAgent(t *testing.T) (*httptest.Server, *fakeDocker) {
	t.Helper()

	socket := filepath.Join(t.TempDir(), "docker.sock")
	ln, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatalf("listen on fake socket: %v", err)
	}
	docker := &fakeDocker{}
	daemon := &http.Server{Handler: docker}
	go daemon.Serve(ln)
	t.Cleanup(func() { daemon.Close() })

	agent := httptest.NewServer(newHandler(testToken, socket))
	t.Cleanup(agent.Close)
	return agent, docker
}

func call(t *testing.T, agent *httptest.Server, method, path, token string) int {
	t.Helper()
	req, err := http.NewRequest(method, agent.URL+path, nil)
	if err != nil {
		t.Fatalf("build %s %s: %v", method, path, err)
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	// Report redirects as they are instead of following them: a redirect
	// that ended up on an allowed route would be a way through.
	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}
	resp.Body.Close()
	return resp.StatusCode
}

// The five calls Lastboard makes reach the daemon, unchanged.
func TestAllowedRoutesReachDocker(t *testing.T) {
	agent, docker := newAgent(t)

	allowed := []struct{ method, path string }{
		{"GET", "/containers/json?all=true"},
		{"GET", "/containers/abc123/stats?stream=false"},
		{"POST", "/containers/abc123/start"},
		{"POST", "/containers/my_app.web-1/stop"},
		{"POST", "/containers/abc123/restart"},
		{"GET", "/containers/abc123/json"},
		{"GET", "/containers/abc123/logs?stdout=1&stderr=1&timestamps=1&tail=100"},
		{"GET", "/info"},
		{"GET", "/system/df"},
	}
	for _, c := range allowed {
		if got := call(t, agent, c.method, c.path, testToken); got != http.StatusOK {
			t.Errorf("%s %s: status %d, want 200", c.method, c.path, got)
		}
	}

	hits := docker.received()
	if len(hits) != len(allowed) {
		t.Fatalf("docker received %d requests, want %d", len(hits), len(allowed))
	}
	for i, c := range allowed {
		path, _, _ := strings.Cut(c.path, "?")
		if hits[i].Method != c.method || hits[i].URL.Path != path {
			t.Errorf("docker received %s %s, want %s %s",
				hits[i].Method, hits[i].URL.Path, c.method, path)
		}
	}
	if got := hits[0].URL.Query().Get("all"); got != "true" {
		t.Errorf("list lost its query: all=%q, want \"true\"", got)
	}
}

// The daemon describes its whole host; the agent lets two figures of it out.
func TestInfoLeavesOnlyTheCapacity(t *testing.T) {
	// With no core list to read, the answer is exactly the daemon's two figures.
	old := cpuInfoPath
	cpuInfoPath = filepath.Join(t.TempDir(), "absent")
	defer func() { cpuInfoPath = old }()
	agent, docker := newAgent(t)
	docker.answer("/info", `{"ID":"SECRET-ID","Name":"prod-1","NCPU":8,"MemTotal":16777216000,"KernelVersion":"6.1","RegistryConfig":{"Secret":"x"},"Swarm":{"NodeID":"abc","RemoteManagers":[{"Addr":"10.0.0.1:2377"}]}}`)

	req, _ := http.NewRequest("GET", agent.URL+"/info?x=1", nil)
	req.Header.Set("Authorization", "Bearer "+testToken)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status %d: %s", resp.StatusCode, body)
	}
	var got map[string]any
	if err := json.Unmarshal(body, &got); err != nil {
		t.Fatalf("answer is not JSON: %v: %s", err, body)
	}
	if len(got) != 2 || got["NCPU"] != float64(8) || got["MemTotal"] != float64(16777216000) {
		t.Errorf("answer = %v, want only NCPU 8 and MemTotal 16777216000", got)
	}
	for _, leak := range []string{"SECRET", "prod-1", "10.0.0.1", "Swarm", "Registry"} {
		if strings.Contains(string(body), leak) {
			t.Errorf("the answer carries %q", leak)
		}
	}
	if q := docker.received()[0].URL.RawQuery; q != "" {
		t.Errorf("the query reached the daemon: %q", q)
	}
}

// The daemon names every image, volume and cache record it has; the agent lets
// the sizes out and nothing that names anything.
func TestDiskUsageLeavesOnlySizes(t *testing.T) {
	agent, docker := newAgent(t)
	docker.answer("/system/df", `{"LayersSize":5000,"Images":[{"Id":"sha256:SECRETID","RepoTags":["registry.corp/app:1"],"Size":3000,"SharedSize":1000,"Containers":0}],"Containers":[{"Id":"c1","Names":["/db-secret"],"SizeRw":40,"State":"exited","Mounts":[{"Source":"/srv/private"}]}],"Volumes":[{"Name":"vol-secret","Mountpoint":"/var/lib/docker/volumes/x","UsageData":{"Size":700,"RefCount":0}}],"BuildCache":[{"ID":"bc1","Description":"RUN secret","Size":90,"InUse":false}]}`)

	req, _ := http.NewRequest("GET", agent.URL+"/system/df?type=volume", nil)
	req.Header.Set("Authorization", "Bearer "+testToken)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status %d: %s", resp.StatusCode, body)
	}
	var got struct {
		LayersSize int64
		Images     []struct{ Size, SharedSize, Containers int64 }
		Containers []struct {
			SizeRw int64
			State  string
		}
		Volumes []struct {
			UsageData struct{ Size, RefCount int64 }
		}
		BuildCache []struct {
			Size  int64
			InUse bool
		}
	}
	if err := json.Unmarshal(body, &got); err != nil {
		t.Fatalf("answer is not JSON: %v: %s", err, body)
	}
	if got.LayersSize != 5000 || got.Images[0].Size != 3000 || got.Images[0].SharedSize != 1000 ||
		got.Containers[0].SizeRw != 40 || got.Containers[0].State != "exited" ||
		got.Volumes[0].UsageData.Size != 700 || got.BuildCache[0].Size != 90 {
		t.Errorf("sizes lost: %s", body)
	}
	for _, leak := range []string{"SECRET", "secret", "registry.corp", "/srv/private", "/var/lib", "RUN"} {
		if strings.Contains(string(body), leak) {
			t.Errorf("the answer carries %q", leak)
		}
	}
	// The client's own query is dropped; the agent asks for the records itself.
	if q := docker.received()[0].URL.RawQuery; q != "verbose=true" {
		t.Errorf("the daemon was asked with %q, want only verbose=true", q)
	}
}

// The shape newer engines and Podman answer — one object per kind, the records
// under Items — leaves as the old one, with the same sizes and still no names.
func TestDiskUsageInTheModernShapeLeavesAsTheOldOne(t *testing.T) {
	agent, docker := newAgent(t)
	docker.answer("/system/df", `{"ImageUsage":{"TotalSize":5000,"Items":[{"Id":"sha256:SECRETID","RepoTags":["registry.corp/app:1"],"Size":3000,"SharedSize":1000,"Containers":0}]},"ContainerUsage":{"Items":[{"Id":"c1","Names":["/db-secret"],"SizeRw":40,"State":"exited"}]},"VolumeUsage":{"Items":[{"Name":"vol-secret","UsageData":{"Size":700,"RefCount":0}}]},"BuildCacheUsage":{"Items":[{"ID":"bc1","Description":"RUN secret","Size":90,"InUse":false}]}}`)

	req, _ := http.NewRequest("GET", agent.URL+"/system/df", nil)
	req.Header.Set("Authorization", "Bearer "+testToken)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	var got struct {
		LayersSize int64
		Images     []struct{ Size, SharedSize, Containers int64 }
		Containers []struct {
			SizeRw int64
			State  string
		}
		Volumes []struct {
			UsageData struct{ Size, RefCount int64 }
		}
		BuildCache []struct {
			Size  int64
			InUse bool
		}
	}
	if err := json.Unmarshal(body, &got); err != nil {
		t.Fatalf("answer is not JSON: %v: %s", err, body)
	}
	if got.LayersSize != 5000 || len(got.Images) != 1 || got.Images[0].Size != 3000 || got.Images[0].SharedSize != 1000 ||
		len(got.Containers) != 1 || got.Containers[0].SizeRw != 40 || got.Containers[0].State != "exited" ||
		len(got.Volumes) != 1 || got.Volumes[0].UsageData.Size != 700 ||
		len(got.BuildCache) != 1 || got.BuildCache[0].Size != 90 {
		t.Errorf("sizes lost: %s", body)
	}
	for _, leak := range []string{"SECRET", "secret", "registry.corp", "RUN"} {
		if strings.Contains(string(body), leak) {
			t.Errorf("the answer carries %q", leak)
		}
	}
}

// onlySizes reads a kind from the old keys, from the modern object in either
// spelling, or not at all; the old keys win when they hold anything, and the
// singular spelling wins over the plural.
func TestOnlySizesPicksTheRightSpellingOfEachKind(t *testing.T) {
	type out struct {
		LayersSize int64
		Images     []struct{ Size int64 }
		Containers []struct{ SizeRw int64 }
		Volumes    []struct{ UsageData struct{ Size int64 } }
		BuildCache []struct{ Size int64 }
	}
	read := func(in string) out {
		t.Helper()
		raw, err := onlySizes([]byte(in))
		if err != nil {
			t.Fatal(err)
		}
		var o out
		if err := json.Unmarshal(raw, &o); err != nil {
			t.Fatalf("%v: %s", err, raw)
		}
		return o
	}

	plural := read(`{"ImagesUsage":{"TotalSize":900,"Items":[{"Size":900}]},"ContainersUsage":{"Items":[{"SizeRw":7}]},"VolumesUsage":{"Items":[{"UsageData":{"Size":8}}]},"BuildCachesUsage":{"Items":[{"Size":9}]}}`)
	if plural.LayersSize != 900 || len(plural.Images) != 1 || len(plural.Containers) != 1 || plural.Containers[0].SizeRw != 7 ||
		len(plural.Volumes) != 1 || plural.Volumes[0].UsageData.Size != 8 || len(plural.BuildCache) != 1 || plural.BuildCache[0].Size != 9 {
		t.Errorf("the plural spelling was not read: %+v", plural)
	}

	both := read(`{"ContainerUsage":{"Items":[{"SizeRw":1}]},"ContainersUsage":{"Items":[{"SizeRw":2}]}}`)
	if len(both.Containers) != 1 || both.Containers[0].SizeRw != 1 {
		t.Errorf("the singular must win over the plural: %+v", both.Containers)
	}

	flat := read(`{"LayersSize":5,"Images":[{"Size":5}],"Containers":[{"SizeRw":3}],"ContainerUsage":{"Items":[{"SizeRw":99}]}}`)
	if flat.LayersSize != 5 || len(flat.Containers) != 1 || flat.Containers[0].SizeRw != 3 {
		t.Errorf("the old keys must win when they hold anything: %+v", flat)
	}

	none := read(`{}`)
	if none.LayersSize != 0 || len(none.Images) != 0 || len(none.Containers) != 0 || len(none.Volumes) != 0 || len(none.BuildCache) != 0 {
		t.Errorf("an empty answer must stay empty: %+v", none)
	}
}

// Which engine is behind the agent is the one thing the version answer lets out.
func TestVersionSaysTheEngineAndNothingElse(t *testing.T) {
	cases := map[string]string{
		`{"Version":"6.2.0","ApiVersion":"1.44","KernelVersion":"6.1-secret","Os":"linux","Components":[{"Name":"Podman Engine","Version":"6.2.0"},{"Name":"Conmon"}]}`:             "podman",
		`{"Version":"28.5.2","ApiVersion":"1.51","KernelVersion":"6.1-secret","Platform":{"Name":"Docker Engine - Community"},"Components":[{"Name":"Engine","Version":"28.5.2"}]}`: "docker",
	}
	for body, want := range cases {
		agent, docker := newAgent(t)
		docker.answer("/version", body)
		req, _ := http.NewRequest("GET", agent.URL+"/version", nil)
		req.Header.Set("Authorization", "Bearer "+testToken)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		out, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		var got struct{ Engine, Version string }
		if err := json.Unmarshal(out, &got); err != nil || got.Engine != want || got.Version == "" {
			t.Errorf("%s: got %s (%v), want engine %s", want, out, err, want)
		}
		if strings.Contains(string(out), "secret") || strings.Contains(string(out), "Kernel") {
			t.Errorf("the answer carries more than the engine: %s", out)
		}
	}
}

// An account of disk use that cannot be read is not passed on as it came.
func TestUnreadableDiskUsageIsNotForwarded(t *testing.T) {
	agent, docker := newAgent(t)
	docker.answer("/system/df", `not json, but with a secret in it`)
	req, _ := http.NewRequest("GET", agent.URL+"/system/df", nil)
	req.Header.Set("Authorization", "Bearer "+testToken)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusBadGateway || strings.Contains(string(body), "secret") {
		t.Errorf("status %d, body %q: want 502 without the original text", resp.StatusCode, body)
	}
}

// An answer that is not the description of a host is not passed on as it came.
func TestUnreadableInfoIsNotForwarded(t *testing.T) {
	agent, docker := newAgent(t)
	docker.answer("/info", `not json, but with a secret in it`)
	req, _ := http.NewRequest("GET", agent.URL+"/info", nil)
	req.Header.Set("Authorization", "Bearer "+testToken)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusBadGateway || strings.Contains(string(body), "secret") {
		t.Errorf("status %d, body %q: want 502 without the original text", resp.StatusCode, body)
	}
}

// Everything outside the allowlist is refused, even with a valid token, and
// never reaches the daemon. These are the calls that would turn a leaked
// token into control of the host.
func TestEverythingElseIsRefused(t *testing.T) {
	agent, docker := newAgent(t)

	refused := []struct{ method, path string }{
		{"POST", "/containers/create"},
		{"POST", "/containers/abc123/exec"},
		{"POST", "/exec/abc123/start"},
		{"DELETE", "/containers/abc123"},
		{"POST", "/containers/abc123/kill"},
		{"POST", "/containers/json"},
		{"GET", "/containers/abc123/archive"},
		{"GET", "/containers/abc123/export"},
		{"GET", "/containers/abc123/top"},
		{"GET", "/images/json"},
		{"POST", "/images/create"},
		{"GET", "/v1.47/containers/json"},
		{"GET", "/containers/../images/json"},
	}
	for _, c := range refused {
		if got := call(t, agent, c.method, c.path, testToken); got < 300 {
			t.Errorf("%s %s: status %d, want it refused", c.method, c.path, got)
		}
	}
	if hits := docker.received(); len(hits) != 0 {
		for _, h := range hits {
			t.Errorf("reached docker: %s %s", h.Method, h.URL.Path)
		}
	}
}

// Without the token nothing is forwarded, and the answer is the same 401 for
// an allowed route and a forbidden one, so it does not reveal which exist.
func TestTokenIsRequired(t *testing.T) {
	agent, docker := newAgent(t)

	for _, token := range []string{"", "wrong", testToken + "x", strings.ToUpper(testToken)} {
		for _, path := range []string{"/containers/json", "/containers/create", "/nothing"} {
			if got := call(t, agent, "GET", path, token); got != http.StatusUnauthorized {
				t.Errorf("GET %s with token %q: status %d, want 401", path, token, got)
			}
		}
	}

	// The scheme is case-insensitive, as RFC 7235 says; the token is not.
	req, _ := http.NewRequest("GET", agent.URL+"/containers/json", nil)
	req.Header.Set("Authorization", "bearer "+testToken)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Errorf("lower-case scheme: status %d, want 200", resp.StatusCode)
	}

	if hits := docker.received(); len(hits) != 1 {
		t.Errorf("docker received %d requests, want only the one with the right token", len(hits))
	}
}

// /health answers without a token, so an operator can check the agent is up
// before they have the token at hand.
func TestHealthIsPublic(t *testing.T) {
	agent, docker := newAgent(t)

	if got := call(t, agent, "GET", "/health", ""); got != http.StatusOK {
		t.Errorf("GET /health: status %d, want 200", got)
	}
	if hits := docker.received(); len(hits) != 0 {
		t.Errorf("/health reached docker %d times; it should not touch the socket", len(hits))
	}
}

// An {id} that is not a plausible container ID or name stops at the agent.
func TestInvalidContainerIDIsRejected(t *testing.T) {
	agent, docker := newAgent(t)

	for _, id := range []string{"-rm", ".hidden", "_x", "a%2Fb", strings.Repeat("a", 129)} {
		path := "/containers/" + id + "/start"
		if got := call(t, agent, "POST", path, testToken); got != http.StatusBadRequest {
			t.Errorf("POST %s: status %d, want 400", path, got)
		}
	}
	if hits := docker.received(); len(hits) != 0 {
		t.Errorf("an invalid id reached docker %d times", len(hits))
	}
}

// Stats always reach Docker as a single reading, whatever the caller asked
// for.
func TestStatsAreASingleReading(t *testing.T) {
	agent, docker := newAgent(t)

	for _, query := range []string{"", "?stream=true", "?stream=1&one-shot=true", "?stream=true&stream=true"} {
		call(t, agent, "GET", "/containers/abc123/stats"+query, testToken)
	}

	hits := docker.received()
	if len(hits) != 4 {
		t.Fatalf("docker received %d requests, want 4", len(hits))
	}
	for i, h := range hits {
		if got := h.URL.Query()["stream"]; len(got) != 1 || got[0] != "false" {
			t.Errorf("request %d reached docker with stream=%q, want exactly [\"false\"]", i, got)
		}
	}
}

// Only the parameters Lastboard sends reach Docker; the rest are dropped on
// the way. Each route is asked with the one parameter that would hurt on it.
func TestOnlyKnownQueryParametersReachDocker(t *testing.T) {
	agent, docker := newAgent(t)

	cases := []struct {
		method, path string
		want         string // the query Docker must receive, encoded
	}{
		{"GET", "/containers/json?all=true&size=true&filters=%7B%7D", "all=true"},
		{"GET", "/containers/json?size=true", ""},
		{"GET", "/containers/abc123/stats?one-shot=true&stream=true", "one-shot=true&stream=false"},
		// Only the one value that makes a reading cheaper goes on; anything else is dropped.
		{"GET", "/containers/abc123/stats?one-shot=1", "stream=false"},
		{"GET", "/containers/abc123/stats?one-shot=false&stream=true", "stream=false"},
		{"GET", "/containers/abc123/stats?size=true", "stream=false"},
		{"POST", "/containers/abc123/start?detachKeys=ctrl-x", ""},
		{"POST", "/containers/abc123/stop?t=999999&signal=SIGKILL", ""},
		{"POST", "/containers/abc123/restart?t=999999", ""},
		// Logs: never followed, at most a thousand lines, since only as a time.
		{"GET", "/containers/abc123/logs?stdout=1&stderr=1&timestamps=1&tail=50&follow=1&details=1&until=9", "follow=0&stderr=1&stdout=1&tail=50&timestamps=1"},
		{"GET", "/containers/abc123/logs?stdout=1&tail=999999&since=1700000000.123456789", "follow=0&since=1700000000.123456789&stdout=1&tail=1000"},
		{"GET", "/containers/abc123/logs?stdout=1&tail=all&since=yesterday", "follow=0&stdout=1&tail=100"},
	}
	for _, c := range cases {
		call(t, agent, c.method, c.path, testToken)
	}

	hits := docker.received()
	if len(hits) != len(cases) {
		t.Fatalf("docker received %d requests, want %d", len(hits), len(cases))
	}
	for i, c := range cases {
		if got := hits[i].URL.RawQuery; got != c.want {
			t.Errorf("%s %s reached docker with query %q, want %q", c.method, c.path, got, c.want)
		}
	}
}

// The agent's token is checked and stops there; Docker never sees it.
func TestTokenIsNotForwarded(t *testing.T) {
	agent, docker := newAgent(t)

	call(t, agent, "GET", "/containers/json", testToken)

	hits := docker.received()
	if len(hits) != 1 {
		t.Fatalf("docker received %d requests, want 1", len(hits))
	}
	if got := hits[0].Header.Get("Authorization"); got != "" {
		t.Errorf("docker received Authorization %q; the token should end at the agent", got)
	}
}

// /health names the build, so an operator can tell which agent a host runs.
func TestHealthCarriesTheVersion(t *testing.T) {
	agent, _ := newAgent(t)

	resp, err := http.Get(agent.URL + "/health")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var body map[string]string
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		t.Fatalf("decode /health: %v", err)
	}
	if body["status"] != "ok" || body["version"] != version {
		t.Errorf("/health = %v, want status ok and version %q", body, version)
	}
}

func TestWeakTokenWarning(t *testing.T) {
	for _, short := range []string{"short", strings.Repeat("a", minTokenLength-1)} {
		if msg := weakTokenWarning(short); !strings.Contains(msg, "characters long") {
			t.Errorf("token %q: got %q, want the length warning", short, msg)
		}
	}
	// The examples are all short too, so the length check alone would warn
	// about them. What is asserted is that they are named for what they are.
	for _, example := range exampleTokens {
		if msg := weakTokenWarning(example); !strings.Contains(msg, "example value") {
			t.Errorf("token %q: got %q, want the example-value warning", example, msg)
		}
	}
	for _, fine := range []string{testToken, strings.Repeat("f", 64)} {
		if msg := weakTokenWarning(fine); msg != "" {
			t.Errorf("token of length %d warned: %s", len(fine), msg)
		}
	}
}

// A container's details leave the agent with the environment reduced to the
// variables' names: the values are where passwords live, and they stay here.
func TestDetailsLeaveWithoutTheEnvironmentsValues(t *testing.T) {
	agent, docker := newAgent(t)
	docker.answer("/containers/abc123/json", `{"Id":"abc123","Name":"/db","Config":{"Image":"postgres","Env":["POSTGRES_PASSWORD=hunter2","PATH=/usr/bin","EMPTY="]}}`)

	req, _ := http.NewRequest("GET", agent.URL+"/containers/abc123/json", nil)
	req.Header.Set("Authorization", "Bearer "+testToken)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var got struct {
		Name   string
		Config struct {
			Image string
			Env   []string
		}
	}
	raw := new(strings.Builder)
	if err := json.NewDecoder(io.TeeReader(resp.Body, raw)).Decode(&got); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if strings.Contains(raw.String(), "hunter2") {
		t.Fatalf("a value left the agent: %s", raw.String())
	}
	if strings.Join(got.Config.Env, ",") != "POSTGRES_PASSWORD,PATH,EMPTY" || got.Name != "/db" || got.Config.Image != "postgres" {
		t.Errorf("details = %+v, want the names and everything else as it was", got)
	}
}

// Details the agent cannot read are not passed on as they came.
func TestUnreadableDetailsAreNotPassedOn(t *testing.T) {
	agent, docker := newAgent(t)
	docker.answer("/containers/abc123/json", `not json, POSTGRES_PASSWORD=hunter2`)
	req, _ := http.NewRequest("GET", agent.URL+"/containers/abc123/json", nil)
	req.Header.Set("Authorization", "Bearer "+testToken)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadGateway {
		t.Errorf("unreadable details = %d, want 502", resp.StatusCode)
	}
	// Docker answered, so the reason is not that it could not be reached.
	if !strings.Contains(string(body), "unreadable container details") {
		t.Errorf("unreadable details said %q, want it named as such", body)
	}
	if strings.Contains(string(body), "hunter2") {
		t.Errorf("the value got through: %q", body)
	}
}

// Eight threads on four cores of one socket: the host says its cores, not just its threads.
func TestPhysicalCoresAreCountedOncePerCore(t *testing.T) {
	var list strings.Builder
	for i := 0; i < 8; i++ {
		fmt.Fprintf(&list, "processor\t: %d\nphysical id\t: 0\ncore id\t\t: %d\nmodel name\t: x\n\n", i, i%4)
	}
	// A second socket whose core numbers repeat the first's: they are other cores.
	list.WriteString("processor\t: 8\nphysical id\t: 1\ncore id\t\t: 0\n\n")
	path := filepath.Join(t.TempDir(), "cpuinfo")
	if err := os.WriteFile(path, []byte(list.String()), 0o600); err != nil {
		t.Fatal(err)
	}
	old := cpuInfoPath
	cpuInfoPath = path
	defer func() { cpuInfoPath = old }()
	if got := physicalCores(); got != 5 {
		t.Errorf("physicalCores = %d, want 5", got)
	}
	out, err := onlyCapacity([]byte(`{"NCPU":9,"MemTotal":1,"Name":"secret"}`))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(out), `"PhysicalCores":5`) || strings.Contains(string(out), "secret") {
		t.Errorf("answer = %s", out)
	}
}

// A kernel that lists no core numbers leaves the figure out instead of guessing.
func TestPhysicalCoresAreLeftOutWhenTheKernelDoesNotSay(t *testing.T) {
	path := filepath.Join(t.TempDir(), "cpuinfo")
	if err := os.WriteFile(path, []byte("processor\t: 0\nmodel name\t: x\n\nprocessor\t: 1\n\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	old := cpuInfoPath
	cpuInfoPath = path
	defer func() { cpuInfoPath = old }()
	out, _ := onlyCapacity([]byte(`{"NCPU":2,"MemTotal":1}`))
	if strings.Contains(string(out), "PhysicalCores") {
		t.Errorf("answer = %s, want no PhysicalCores", out)
	}
}
