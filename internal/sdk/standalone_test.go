package sdk

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestStandaloneConsumerUsesOnlyCopiedSDK(t *testing.T) {
	root := t.TempDir()
	t.Setenv("GOPROXY", "off")
	t.Setenv("GOWORK", "off")
	dir := filepath.Join(root, "sdks")
	writeFixture(t, dir, "go.mod", "module example.org/sdk\n\ngo 1.27.4\n")
	if err := generate(dir, "single", "voice", "Transcribe", ""); err != nil {
		t.Fatal(err)
	}
	check := func(want string) {
		t.Helper()
		err := Check(CheckOptions{Dir: dir, RunStandalone: true})
		if want == "" {
			if err != nil {
				t.Fatal(err)
			}
		} else if err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("wanted %q, got %v", want, err)
		}
	}
	// A generated, unimplemented method must fail the consumer acceptance test.
	check("not implemented")
	writeFixture(t, dir, "repository-only.txt", "present only in original checkout")
	writeFixture(t, dir, "voice/client.go", `package voice
import ("os"; "path/filepath"; "runtime"; "context")
type Client struct{}
func New(Config)*Client {return &Client{}}
func (*Client) Transcribe(context.Context,TranscribeInput)(TranscribeResult,error) {
 _,file,_,_:=runtime.Caller(0)
 _,err:=os.Stat(filepath.Join(filepath.Dir(file),"../repository-only.txt"))
 return TranscribeResult{},err
}`)
	if _, err := runGo(dir, "test", "./voice/testdata/consumer_test.go"); err != nil {
		t.Fatal(err)
	}
	check("repository-only.txt")
	writeFixture(t, dir, "voice/client.go", `package voice
import "context"
type Client struct{}
func New(Config)*Client{
 c:=&Client{}
 _,_ = c.Transcribe(context.Background(),TranscribeInput{})
 return c
}
func (*Client) String() string {return "voice"}
type Diagnostic int
func (Diagnostic) Error() string { return "diagnostic" }
func (*Client) Transcribe(context.Context,TranscribeInput)(TranscribeResult,error){return TranscribeResult{},nil}`)
	check("")
	writeFixture(t, dir, "voice/testdata/consumer_test.go", `package consumer_test
import "testing"
func TestSkipped(t *testing.T){t.Skip("no operation")}`)
	check("no passing tests")
	writeFixture(t, dir, "voice/testdata/consumer_test.go", `package consumer_test
import ("testing"; "example.org/sdk/voice")
func TestOnlyConstruct(t *testing.T){if voice.New(voice.Config{})==nil {t.Fatal("nil client")}}`)
	check("no SDK operation")
	writeFixture(t, dir, "voice/testdata/consumer_test.go", `package consumer_test
import ("testing"; "example.org/sdk/voice")
func TestDiagnosticsOnly(t *testing.T){
 c:=voice.New(voice.Config{})
 if c.String()!="voice" || voice.Diagnostic(1).Error()!="diagnostic"{ t.Fatal("formatting") }
 if false { _,_=c.Transcribe(t.Context(),voice.TranscribeInput{}) }
}`)
	check("no SDK operation")
	writeFixture(t, dir, "voice/internal/hidden/token.go", "package hidden\nconst Token=1\n")
	writeFixture(t, dir, "voice/testdata/consumer_test.go", `package consumer_test
import ("testing"; "example.org/sdk/voice/internal/hidden")
func TestPrivate(t *testing.T){t.Log(hidden.Token)}`)
	check("use of internal package")
	if err := os.Remove(filepath.Join(dir, "voice/testdata/consumer_test.go")); err != nil {
		t.Fatal(err)
	}
	check("consumer_test.go")
	if _, err := os.Stat(filepath.Join(dir, "voice/go.mod")); !os.IsNotExist(err) {
		t.Fatal("source directory acquired go.mod")
	}
}

func TestParallelStandaloneSDKsDeterministicOrderCacheAndCoverage(t *testing.T) {
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	t.Setenv("GOPROXY", "off")
	t.Setenv("GOWORK", "off")

	root := t.TempDir()
	dir := filepath.Join(root, "sdks")
	writeFixture(t, dir, "go.mod", "module example.org/sdks\n\ngo 1.27.4\n")
	for _, spec := range []struct{ name, op string }{
		{"alpha", "Alpha"},
		{"beta", "Beta"},
		{"gamma", "Gamma"},
	} {
		if err := generate(dir, "single", spec.name, spec.op, ""); err != nil {
			t.Fatal(err)
		}
	}

	// Implement beta cleanly while alpha and gamma fail with distinct errors.
	writeFixture(t, dir, "beta/client.go", `package beta
import "context"
type Client struct{}
func New(Config) *Client { return &Client{} }
func (*Client) Beta(context.Context, BetaInput) (BetaResult, error) { return BetaResult{}, nil }
`)
	// Verify parallel execution preserves deterministic alphabetical error order: alpha before gamma.
	for attempt := 0; attempt < 3; attempt++ {
		err := Check(CheckOptions{Dir: dir, RunStandalone: true, Jobs: 3, Stdout: io.Discard, Stderr: io.Discard})
		if err == nil {
			t.Fatal("expected alpha and gamma failures")
		}
		msg := err.Error()
		alphaIdx := strings.Index(msg, "alpha [standalone]")
		gammaIdx := strings.Index(msg, "gamma [standalone]")
		if alphaIdx < 0 || gammaIdx < 0 {
			t.Fatalf("attempt %d: missing expected SDK failures in:\n%s", attempt, msg)
		}
		if alphaIdx >= gammaIdx {
			t.Fatalf("attempt %d: non-deterministic error order (alpha at %d, gamma at %d):\n%s", attempt, alphaIdx, gammaIdx, msg)
		}
		if strings.Contains(msg, "beta [standalone]") {
			t.Fatalf("attempt %d: unexpected beta failure:\n%s", attempt, msg)
		}
	}

	// Now fix alpha and gamma and instrument alpha's unit test and consumer test with HTTP counters
	// to verify SDK unit tests use Go's test cache (unless NoTestCache is set) while consumer
	// coverage tests always run uncached so operation evidence is freshly verified.
	var unitHits, consumerHits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/unit":
			unitHits.Add(1)
		case "/consumer":
			consumerHits.Add(1)
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	writeFixture(t, dir, "alpha/client.go", `package alpha
import "context"
type Client struct{}
func New(Config) *Client { return &Client{} }
func (*Client) Alpha(context.Context, AlphaInput) (AlphaResult, error) { return AlphaResult{}, nil }
`)
	writeFixture(t, dir, "alpha/alpha_test.go", fmt.Sprintf(`package alpha
import ("net/http"; "testing")
func TestUnit(t *testing.T) {
	resp, err := http.Get(%q)
	if err != nil { t.Fatal(err) }
	_ = resp.Body.Close()
}
`, srv.URL+"/unit"))
	writeFixture(t, dir, "alpha/testdata/consumer_test.go", fmt.Sprintf(`package consumer_test
import ("net/http"; "testing"; "example.org/sdks/alpha")
func TestConsumer(t *testing.T) {
	resp, err := http.Get(%q)
	if err != nil { t.Fatal(err) }
	_ = resp.Body.Close()
	c := alpha.New(alpha.Config{})
	if _, err := c.Alpha(t.Context(), alpha.AlphaInput{}); err != nil { t.Fatal(err) }
}
`, srv.URL+"/consumer"))
	writeFixture(t, dir, "gamma/client.go", `package gamma
import "context"
type Client struct{}
func New(Config) *Client { return &Client{} }
func (*Client) Gamma(context.Context, GammaInput) (GammaResult, error) { return GammaResult{}, nil }
`)

	past := time.Now().Add(-time.Minute)
	_ = filepath.WalkDir(dir, func(path string, d os.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			_ = os.Chtimes(path, past, past)
		}
		return nil
	})

	// Run 1 (cold): both unit test and consumer coverage test execute.
	if err := Check(CheckOptions{Dir: dir, RunStandalone: true, Jobs: 3, Stdout: io.Discard, Stderr: io.Discard}); err != nil {
		t.Fatalf("run 1: %v", err)
	}
	if unitHits.Load() != 1 || consumerHits.Load() != 1 {
		t.Fatalf("run 1 hits: unit=%d consumer=%d, want 1 and 1", unitHits.Load(), consumerHits.Load())
	}

	// Run 2 (warm, default): SDK unit test hits Go test cache; consumer coverage test still runs fresh.
	if err := Check(CheckOptions{Dir: dir, RunStandalone: true, Jobs: 3, Stdout: io.Discard, Stderr: io.Discard}); err != nil {
		t.Fatalf("run 2: %v", err)
	}
	if unitHits.Load() != 1 || consumerHits.Load() != 2 {
		t.Fatalf("run 2 hits: unit=%d consumer=%d, want 1 and 2", unitHits.Load(), consumerHits.Load())
	}

	// Run 3 (--no-test-cache): both SDK unit test and consumer test run fresh.
	if err := Check(CheckOptions{Dir: dir, RunStandalone: true, NoTestCache: true, Jobs: 3, Stdout: io.Discard, Stderr: io.Discard}); err != nil {
		t.Fatalf("run 3: %v", err)
	}
	if unitHits.Load() != 2 || consumerHits.Load() != 3 {
		t.Fatalf("run 3 hits: unit=%d consumer=%d, want 2 and 3", unitHits.Load(), consumerHits.Load())
	}

	// Regression check: removing the SDK operation call on an already-cached passing SDK
	// must immediately fail coverage verification (zero stale evidence leakage).
	writeFixture(t, dir, "alpha/testdata/consumer_test.go", `package consumer_test
import ("testing"; "example.org/sdks/alpha")
func TestOnlyNew(t *testing.T) {
	if alpha.New(alpha.Config{}) == nil { t.Fatal("nil") }
}
`)
	err := Check(CheckOptions{Dir: dir, RunStandalone: true, Jobs: 3, Stdout: io.Discard, Stderr: io.Discard})
	if err == nil || !strings.Contains(err.Error(), "no SDK operation") {
		t.Fatalf("expected under-covered consumer failure, got %v", err)
	}
}
