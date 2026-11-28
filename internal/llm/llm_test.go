package llm

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/luisdvss/docty/internal/auth"
	"github.com/luisdvss/docty/internal/config"
)

func testSettings(url string) Settings {
	return Settings{
		Provider:  "openai-compatible",
		BaseURL:   url,
		Model:     "test-model",
		APIKey:    "test-key",
		Timeout:   5 * time.Second,
		MaxTokens: 100,
	}
}

func TestAnswerSuccess(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("Authorization"); got != "Bearer test-key" {
			t.Errorf("Authorization = %q", got)
		}
		var req chatRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Error(err)
		}
		if len(req.Messages) != 2 {
			t.Fatalf("mensajes = %d", len(req.Messages))
		}
		if !strings.Contains(req.Messages[1].Content, "[1] Array.prototype.map") {
			t.Errorf("contexto sin chunk: %q", req.Messages[1].Content)
		}
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"choices":[{"message":{"content":"Usa map() [1]."}}]}`)
	}))
	defer srv.Close()

	c := New(testSettings(srv.URL))
	a, err := c.Answer(context.Background(), "¿qué hace map?", []Chunk{
		{N: 1, Symbol: "Array.prototype.map", Heading: "Summary", URL: "u", Body: "crea un array"},
	}, "es")
	if err != nil {
		t.Fatal(err)
	}
	if !a.Grounded || len(a.Citations) != 1 || a.Citations[0] != 1 {
		t.Errorf("answer = %+v", a)
	}
	if a.Text != "Usa map() [1]." {
		t.Errorf("texto = %q", a.Text)
	}
}

func TestAnswerRateLimited(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	defer srv.Close()

	c, _ := testClient(testSettings(srv.URL))
	_, err := c.Answer(context.Background(), "q", []Chunk{{N: 1, Body: "x"}}, "es")
	if !errors.Is(err, ErrRateLimited) {
		t.Errorf("err = %v, want ErrRateLimited", err)
	}
}

func TestAnswerUnauthorized(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer srv.Close()

	c := New(testSettings(srv.URL))
	_, err := c.Answer(context.Background(), "q", []Chunk{{N: 1, Body: "x"}}, "es")
	if !errors.Is(err, ErrUnauthorized) {
		t.Errorf("err = %v, want ErrUnauthorized", err)
	}
}

func TestAnswerModelNotFound(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
		io.WriteString(w, `{"error":{"message":"The model does not exist","type":"invalid_request_error","code":"model_not_found"}}`)
	}))
	defer srv.Close()

	c := New(testSettings(srv.URL))
	_, err := c.Answer(context.Background(), "q", []Chunk{{N: 1, Body: "x"}}, "es")
	if !errors.Is(err, ErrModelNotFound) {
		t.Fatalf("err = %v, want ErrModelNotFound", err)
	}
	for _, want := range []string{"test-model", "docty config set llm.model", "docty config unset llm.model"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("err = %q, want %q", err, want)
		}
	}
}

func TestProviderErrorModelNotFoundByCode(t *testing.T) {
	err := providerError(http.StatusBadRequest, []byte(`{"error":{"message":"unknown model","code":"model_not_found"}}`), "m", 0)
	if !errors.Is(err, ErrModelNotFound) {
		t.Fatalf("err = %v, want ErrModelNotFound", err)
	}
}

// sleepRecorder records retry delays without actually sleeping.
type sleepRecorder struct {
	delays []time.Duration
}

func (s *sleepRecorder) sleep(ctx context.Context, d time.Duration) error {
	s.delays = append(s.delays, d)
	return ctx.Err()
}

// testClient returns a client with deterministic backoff that does not wait.
func testClient(s Settings) (*Client, *sleepRecorder) {
	c := New(s)
	rec := &sleepRecorder{}
	c.sleep = rec.sleep
	c.jitter = func(d time.Duration) time.Duration { return d }
	return c, rec
}

func TestAnswerRetriesTransientStatus(t *testing.T) {
	tests := []struct {
		name   string
		status int
	}{
		{"429", http.StatusTooManyRequests},
		{"500", http.StatusInternalServerError},
		{"502", http.StatusBadGateway},
		{"503", http.StatusServiceUnavailable},
		{"504", http.StatusGatewayTimeout},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var calls atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if calls.Add(1) == 1 {
					w.WriteHeader(tt.status)
					return
				}
				io.WriteString(w, `{"choices":[{"message":{"content":"ok [1]"}}]}`)
			}))
			defer srv.Close()

			c, rec := testClient(testSettings(srv.URL))
			a, err := c.Answer(context.Background(), "q", []Chunk{{N: 1, Body: "x"}}, "es")
			if err != nil {
				t.Fatalf("err = %v", err)
			}
			if a.Text != "ok [1]" {
				t.Errorf("texto = %q", a.Text)
			}
			if got := calls.Load(); got != 2 {
				t.Errorf("llamadas = %d, want 2", got)
			}
			if len(rec.delays) != 1 || rec.delays[0] != retryBase {
				t.Errorf("esperas = %v", rec.delays)
			}
		})
	}
}

func TestAnswerGivesUpAfterMaxAttempts(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer srv.Close()

	c, rec := testClient(testSettings(srv.URL))
	_, err := c.Answer(context.Background(), "q", []Chunk{{N: 1, Body: "x"}}, "es")
	if !errors.Is(err, ErrProviderUnavailable) {
		t.Fatalf("err = %v, want ErrProviderUnavailable", err)
	}
	if got := calls.Load(); got != maxAttempts {
		t.Errorf("llamadas = %d, want %d", got, maxAttempts)
	}
	if len(rec.delays) != maxAttempts-1 {
		t.Errorf("esperas = %v", rec.delays)
	}
	if rec.delays[0] != retryBase || rec.delays[1] != 2*retryBase {
		t.Errorf("backoff = %v", rec.delays)
	}
}

func TestAnswerHonorsRetryAfter(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			w.Header().Set("Retry-After", "3")
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		io.WriteString(w, `{"choices":[{"message":{"content":"ok [1]"}}]}`)
	}))
	defer srv.Close()

	c, rec := testClient(testSettings(srv.URL))
	if _, err := c.Answer(context.Background(), "q", []Chunk{{N: 1, Body: "x"}}, "es"); err != nil {
		t.Fatal(err)
	}
	if len(rec.delays) != 1 || rec.delays[0] != 3*time.Second {
		t.Errorf("esperas = %v, want 3s", rec.delays)
	}
}

func TestAnswerDoesNotRetryWhenRetryAfterExceedsBudget(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.Header().Set("Retry-After", "120")
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	defer srv.Close()

	c, rec := testClient(testSettings(srv.URL))
	_, err := c.Answer(context.Background(), "q", []Chunk{{N: 1, Body: "x"}}, "es")
	if !errors.Is(err, ErrRateLimited) {
		t.Fatalf("err = %v, want ErrRateLimited", err)
	}
	if got := calls.Load(); got != 1 {
		t.Errorf("llamadas = %d, want 1", got)
	}
	if len(rec.delays) != 0 {
		t.Errorf("no debería esperar: %v", rec.delays)
	}
}

func TestAnswerDoesNotRetryPermanentErrors(t *testing.T) {
	tests := []struct {
		name   string
		status int
	}{
		{"400", http.StatusBadRequest},
		{"401", http.StatusUnauthorized},
		{"404", http.StatusNotFound},
		{"422", http.StatusUnprocessableEntity},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var calls atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				w.WriteHeader(tt.status)
			}))
			defer srv.Close()

			c, _ := testClient(testSettings(srv.URL))
			if _, err := c.Answer(context.Background(), "q", []Chunk{{N: 1, Body: "x"}}, "es"); err == nil {
				t.Fatal("se esperaba error")
			}
			if got := calls.Load(); got != 1 {
				t.Errorf("llamadas = %d, want 1", got)
			}
		})
	}
}

func TestAnswerStopsRetryingWhenContextIsCancelled(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer srv.Close()

	ctx, cancel := context.WithCancel(context.Background())
	c := New(testSettings(srv.URL))
	c.jitter = func(d time.Duration) time.Duration { return d }
	c.sleep = func(ctx context.Context, d time.Duration) error {
		cancel()
		return ctx.Err()
	}
	_, err := c.Answer(ctx, "q", []Chunk{{N: 1, Body: "x"}}, "es")
	if !errors.Is(err, context.Canceled) {
		t.Errorf("err = %v, want context.Canceled", err)
	}
}

func TestAnswerAppliesTimeout(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(300 * time.Millisecond)
		io.WriteString(w, `{"choices":[{"message":{"content":"tarde [1]"}}]}`)
	}))
	defer srv.Close()

	s := testSettings(srv.URL)
	s.Timeout = 50 * time.Millisecond
	c, _ := testClient(s)
	start := time.Now()
	_, err := c.Answer(context.Background(), "q", []Chunk{{N: 1, Body: "x"}}, "es")
	if err == nil {
		t.Fatal("se esperaba timeout")
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Errorf("el timeout tardó %s", elapsed)
	}
}

func TestParseRetryAfter(t *testing.T) {
	if got := parseRetryAfter("7"); got != 7*time.Second {
		t.Errorf("segundos = %v", got)
	}
	if got := parseRetryAfter("0"); got != 0 {
		t.Errorf("cero = %v", got)
	}
	if got := parseRetryAfter("-5"); got != 0 {
		t.Errorf("negativo = %v", got)
	}
	if got := parseRetryAfter(""); got != 0 {
		t.Errorf("vacío = %v", got)
	}
	if got := parseRetryAfter("no es una fecha"); got != 0 {
		t.Errorf("inválido = %v", got)
	}
	future := time.Now().Add(2 * time.Second).UTC().Format(http.TimeFormat)
	if got := parseRetryAfter(future); got <= 0 || got > 3*time.Second {
		t.Errorf("fecha = %v", got)
	}
	past := time.Now().Add(-time.Minute).UTC().Format(http.TimeFormat)
	if got := parseRetryAfter(past); got != 0 {
		t.Errorf("fecha pasada = %v", got)
	}
}

func TestStreamIdleTimeout(t *testing.T) {
	old := minStreamIdle
	minStreamIdle = 80 * time.Millisecond
	t.Cleanup(func() { minStreamIdle = old })

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		flusher := w.(http.Flusher)
		io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"Hola\"}}]}\n\n")
		flusher.Flush()
		time.Sleep(400 * time.Millisecond)
	}))
	defer srv.Close()

	s := testSettings(srv.URL)
	s.Timeout = 80 * time.Millisecond
	c, _ := testClient(s)
	var buf bytes.Buffer
	_, err := c.AnswerStream(context.Background(), "q", []Chunk{{N: 1, Body: "x"}}, "es", &buf)
	if err == nil || !strings.Contains(err.Error(), "inactivo") {
		t.Errorf("err = %v, want inactividad", err)
	}
	if buf.String() != "Hola" {
		t.Errorf("stream = %q", buf.String())
	}
}

func TestStreamIsNotRetriedAfterFirstDelta(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		flusher := w.(http.Flusher)
		io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"Parcial\"}}]}\n\n")
		flusher.Flush()
		hj, ok := w.(http.Hijacker)
		if !ok {
			return
		}
		if conn, _, err := hj.Hijack(); err == nil {
			conn.Close()
		}
	}))
	defer srv.Close()

	c, rec := testClient(testSettings(srv.URL))
	var buf bytes.Buffer
	_, err := c.AnswerStream(context.Background(), "q", []Chunk{{N: 1, Body: "x"}}, "es", &buf)
	if err == nil {
		t.Fatal("se esperaba un error de stream")
	}
	if got := calls.Load(); got != 1 {
		t.Errorf("llamadas = %d, want 1", got)
	}
	if len(rec.delays) != 0 {
		t.Errorf("no debería reintentar: %v", rec.delays)
	}
	if buf.String() != "Parcial" {
		t.Errorf("stream = %q", buf.String())
	}
}

func TestAnswerUngroundedWhenCitationIsInvalid(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, `{"choices":[{"message":{"content":"Inventado [9]."}}]}`)
	}))
	defer srv.Close()

	c := New(testSettings(srv.URL))
	a, err := c.Answer(context.Background(), "q", []Chunk{{N: 1, Body: "x"}}, "es")
	if err != nil {
		t.Fatal(err)
	}
	if a.Grounded {
		t.Error("una cita fuera de rango no puede ser grounded")
	}
	if len(a.Citations) != 0 {
		t.Errorf("citations = %v", a.Citations)
	}
}

func TestResolvePresets(t *testing.T) {
	restore := auth.SetStore(auth.NewMemoryStore())
	defer restore()
	t.Setenv("DOCTY_API_KEY", "")

	s, err := Resolve(config.LLM{Provider: "groq", APIKey: "k"})
	if err != nil {
		t.Fatal(err)
	}
	if s.BaseURL != "https://api.groq.com/openai/v1" || s.Model != "openai/gpt-oss-20b" {
		t.Errorf("settings = %+v", s)
	}

	s, err = Resolve(config.LLM{Provider: "openrouter", APIKey: "k"})
	if err != nil {
		t.Fatal(err)
	}
	if s.BaseURL != "https://openrouter.ai/api/v1" || s.Model != "google/gemma-4-31b-it:free" {
		t.Errorf("settings = %+v", s)
	}

	if _, err := Resolve(config.LLM{Provider: "groq"}); !errors.Is(err, ErrNoKey) {
		t.Errorf("err = %v, want ErrNoKey", err)
	}

	if _, err := Resolve(config.LLM{}); !errors.Is(err, ErrNotConfigured) {
		t.Errorf("err = %v, want ErrNotConfigured", err)
	}
}

func TestResolveProviderDoesNotNeedKey(t *testing.T) {
	s, err := ResolveProvider(config.LLM{Provider: "groq"})
	if err != nil {
		t.Fatal(err)
	}
	if s.APIKey != "" || s.Model == "" || s.BaseURL == "" {
		t.Errorf("settings = %+v", s)
	}
}

func TestResolveKeyPrecedence(t *testing.T) {
	restore := auth.SetStore(auth.NewMemoryStore())
	defer restore()
	if err := auth.SetKey("groq", "", "from-keyring"); err != nil {
		t.Fatal(err)
	}

	t.Setenv("DOCTY_API_KEY", "from-env")
	key, source, err := ResolveKey(config.LLM{Provider: "groq", APIKey: "from-config"})
	if err != nil {
		t.Fatal(err)
	}
	if key != "from-env" || source != KeySourceEnv {
		t.Errorf("env: key=%q source=%q", key, source)
	}

	t.Setenv("DOCTY_API_KEY", "")
	key, source, err = ResolveKey(config.LLM{Provider: "groq", APIKey: "from-config"})
	if err != nil {
		t.Fatal(err)
	}
	if key != "from-config" || source != KeySourceConfig {
		t.Errorf("config: key=%q source=%q", key, source)
	}

	key, source, err = ResolveKey(config.LLM{Provider: "groq"})
	if err != nil {
		t.Fatal(err)
	}
	if key != "from-keyring" || source != KeySourceKeyring {
		t.Errorf("keyring: key=%q source=%q", key, source)
	}

	key, source, err = ResolveKey(config.LLM{Provider: "openrouter"})
	if err != nil {
		t.Fatal(err)
	}
	if key != "" || source != KeySourceNone {
		t.Errorf("sin clave: key=%q source=%q", key, source)
	}
}

func TestResolveUsesKeyring(t *testing.T) {
	restore := auth.SetStore(auth.NewMemoryStore())
	defer restore()
	t.Setenv("DOCTY_API_KEY", "")
	if err := auth.SetKey("groq", "", "from-keyring"); err != nil {
		t.Fatal(err)
	}

	s, err := Resolve(config.LLM{Provider: "groq"})
	if err != nil {
		t.Fatal(err)
	}
	if s.APIKey != "from-keyring" {
		t.Errorf("APIKey = %q", s.APIKey)
	}
}

type failingKeyring struct{}

func (failingKeyring) Set(service, user, password string) error { return nil }
func (failingKeyring) Get(service, user string) (string, error) {
	return "", errors.New("dbus no disponible")
}
func (failingKeyring) Delete(service, user string) error { return nil }

func TestResolveOpenAICompatibleIgnoresKeyringError(t *testing.T) {
	restore := auth.SetStore(failingKeyring{})
	defer restore()
	t.Setenv("DOCTY_API_KEY", "")

	s, err := Resolve(config.LLM{
		Provider: "openai-compatible",
		BaseURL:  "http://127.0.0.1:1234/v1",
		Model:    "local",
	})
	if err != nil {
		t.Fatal(err)
	}
	if s.APIKey != "" {
		t.Errorf("APIKey = %q", s.APIKey)
	}
}

func TestResolvePresetSurfacesKeyringError(t *testing.T) {
	restore := auth.SetStore(failingKeyring{})
	defer restore()
	t.Setenv("DOCTY_API_KEY", "")

	_, err := Resolve(config.LLM{Provider: "groq"})
	if err == nil || !strings.Contains(err.Error(), "keyring") {
		t.Errorf("err = %v", err)
	}
}

func TestCacheRoundTrip(t *testing.T) {
	c := NewCache(t.TempDir())
	chunks := []Chunk{{N: 1, Symbol: "A", Heading: "H", URL: "u", Body: "b"}}
	key := Key("q", "m", "es", 0, 600, chunks)

	if _, ok := c.Get(key); ok {
		t.Fatal("caché vacía devolvió un valor")
	}
	a := Answer{Text: "hola [1]", Grounded: true, Citations: []int{1}, Model: "m"}
	if err := c.Put(key, a); err != nil {
		t.Fatal(err)
	}
	got, ok := c.Get(key)
	if !ok || got.Text != a.Text || !got.Grounded {
		t.Errorf("got = %+v, ok=%v", got, ok)
	}

	if Key("q2", "m", "es", 0, 600, chunks) == key {
		t.Error("la clave no cambia con la pregunta")
	}
	if Key("q", "m", "en", 0, 600, chunks) == key {
		t.Error("la clave no cambia con el idioma")
	}
	if Key("q", "m", "es", 0.5, 600, chunks) == key {
		t.Error("la clave no cambia con temperature")
	}
	if Key("q", "m", "es", 0, 1200, chunks) == key {
		t.Error("la clave no cambia con max_tokens")
	}
}

func TestCacheKeyIncludesChunkContent(t *testing.T) {
	base := []Chunk{{N: 1, Symbol: "A", Kind: "method", Heading: "H", URL: "u", Body: "b"}}
	key := Key("q", "m", "es", 0, 600, base)

	cases := []struct {
		name   string
		chunks []Chunk
	}{
		{"body", []Chunk{{N: 1, Symbol: "A", Kind: "method", Heading: "H", URL: "u", Body: "b2"}}},
		{"kind", []Chunk{{N: 1, Symbol: "A", Kind: "property", Heading: "H", URL: "u", Body: "b"}}},
		{"number", []Chunk{{N: 2, Symbol: "A", Kind: "method", Heading: "H", URL: "u", Body: "b"}}},
		{"symbol", []Chunk{{N: 1, Symbol: "B", Kind: "method", Heading: "H", URL: "u", Body: "b"}}},
	}
	for _, tc := range cases {
		if got := Key("q", "m", "es", 0, 600, tc.chunks); got == key {
			t.Errorf("la clave no cambia con %s", tc.name)
		}
	}
	if got := Key("q", "m", "es", 0, 600, []Chunk{{N: 1, Symbol: "A", Kind: "method", Heading: "H", URL: "u", Body: "b"}}); got != key {
		t.Error("la misma entrada debería producir la misma clave")
	}
}

func TestCacheStatsAndClear(t *testing.T) {
	dir := t.TempDir()
	c := NewCache(dir)
	for _, q := range []string{"q1", "q2"} {
		chunks := []Chunk{{N: 1, Symbol: "A", Heading: "H", URL: "u", Body: "b"}}
		if err := c.Put(Key(q, "m", "es", 0, 600, chunks), Answer{Text: "hola [1]", Grounded: true}); err != nil {
			t.Fatal(err)
		}
	}

	st := c.Stats()
	if st.Answers != 2 || st.Bytes <= 0 || st.Oldest.IsZero() || st.Newest.IsZero() {
		t.Errorf("stats = %+v", st)
	}
	if st.HintShown {
		t.Error("el aviso no debería estar marcado todavía")
	}

	hint := filepath.Join(dir, "llm-hint")
	if err := os.WriteFile(hint, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if st := c.Stats(); !st.HintShown {
		t.Error("Stats no detectó el marcador del aviso")
	}

	keep := filepath.Join(dir, "keep.txt")
	if err := os.WriteFile(keep, []byte("no tocar"), 0o600); err != nil {
		t.Fatal(err)
	}
	result, err := c.Clear()
	if err != nil {
		t.Fatal(err)
	}
	if result.Answers != 2 || result.Bytes <= 0 || !result.HintRemoved {
		t.Errorf("resultado = %+v", result)
	}
	if _, err := os.Stat(filepath.Join(dir, "answers")); !os.IsNotExist(err) {
		t.Errorf("answers debería haberse eliminado: %v", err)
	}
	if _, err := os.Stat(hint); !os.IsNotExist(err) {
		t.Errorf("llm-hint debería haberse eliminado: %v", err)
	}
	if _, err := os.Stat(keep); err != nil {
		t.Errorf("keep.txt no debería tocarse: %v", err)
	}

	result, err = c.Clear()
	if err != nil {
		t.Fatal(err)
	}
	if result.Answers != 0 || result.Bytes != 0 || result.HintRemoved {
		t.Errorf("segundo clear = %+v", result)
	}
}

func TestAnswerStreamSSE(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req chatRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Errorf("decode: %v", err)
		}
		if !req.Stream {
			t.Error("la petición no pidió stream")
		}
		if got := r.Header.Get("Accept"); got != "text/event-stream" {
			t.Errorf("Accept = %q", got)
		}
		w.Header().Set("Content-Type", "text/event-stream")
		flusher, ok := w.(http.Flusher)
		if !ok {
			t.Error("el ResponseWriter no implementa Flusher")
			return
		}
		io.WriteString(w, ": OPENROUTER PROCESSING\n\n")
		io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"Hola \"}}]}\n\n")
		flusher.Flush()
		io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"mundo [1]\"}}]}\n\n")
		flusher.Flush()
		io.WriteString(w, "data: [DONE]\n\n")
	}))
	defer srv.Close()

	c := New(testSettings(srv.URL))
	var buf bytes.Buffer
	a, err := c.AnswerStream(context.Background(), "q", []Chunk{
		{N: 1, Symbol: "A", Heading: "Summary", URL: "u", Body: "x"},
	}, "es", &buf)
	if err != nil {
		t.Fatal(err)
	}
	if got := buf.String(); got != "Hola mundo [1]" {
		t.Errorf("stream = %q", got)
	}
	if a.Text != "Hola mundo [1]" || !a.Grounded || len(a.Citations) != 1 || a.Citations[0] != 1 {
		t.Errorf("answer = %+v", a)
	}
}

func TestAnswerStreamJSONFallback(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"choices":[{"message":{"content":"Usa map() [1]."}}]}`)
	}))
	defer srv.Close()

	c := New(testSettings(srv.URL))
	var buf bytes.Buffer
	a, err := c.AnswerStream(context.Background(), "q", []Chunk{
		{N: 1, Symbol: "A", Heading: "Summary", URL: "u", Body: "x"},
	}, "es", &buf)
	if err != nil {
		t.Fatal(err)
	}
	if got := buf.String(); got != "Usa map() [1]." {
		t.Errorf("stream = %q", got)
	}
	if a.Text != "Usa map() [1]." || !a.Grounded {
		t.Errorf("answer = %+v", a)
	}
}

func TestAnswerStreamProviderErrors(t *testing.T) {
	tests := []struct {
		status int
		want   error
	}{
		{http.StatusTooManyRequests, ErrRateLimited},
		{http.StatusUnauthorized, ErrUnauthorized},
		{http.StatusForbidden, ErrUnauthorized},
	}
	for _, tt := range tests {
		t.Run(http.StatusText(tt.status), func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(tt.status)
			}))
			defer srv.Close()

			c, _ := testClient(testSettings(srv.URL))
			var buf bytes.Buffer
			_, err := c.AnswerStream(context.Background(), "q", []Chunk{{N: 1, Body: "x"}}, "es", &buf)
			if !errors.Is(err, tt.want) {
				t.Errorf("err = %v, want %v", err, tt.want)
			}
			if buf.Len() != 0 {
				t.Errorf("se escribió %q antes de fallar", buf.String())
			}
		})
	}
}

func TestAnswerStreamErrorEvent(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, "data: {\"error\":{\"message\":\"boom\"}}\n\n")
	}))
	defer srv.Close()

	c := New(testSettings(srv.URL))
	var buf bytes.Buffer
	_, err := c.AnswerStream(context.Background(), "q", []Chunk{{N: 1, Body: "x"}}, "es", &buf)
	if err == nil || !strings.Contains(err.Error(), "boom") {
		t.Errorf("err = %v", err)
	}
}

func TestAnswerStreamEmpty(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, "data: [DONE]\n\n")
	}))
	defer srv.Close()

	c := New(testSettings(srv.URL))
	var buf bytes.Buffer
	_, err := c.AnswerStream(context.Background(), "q", []Chunk{{N: 1, Body: "x"}}, "es", &buf)
	if err == nil || !strings.Contains(err.Error(), "vacía") {
		t.Errorf("err = %v", err)
	}
}

func TestAnswerStreamUngrounded(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"Inventado [9].\"}}]}\n\n")
		io.WriteString(w, "data: [DONE]\n\n")
	}))
	defer srv.Close()

	c := New(testSettings(srv.URL))
	var buf bytes.Buffer
	a, err := c.AnswerStream(context.Background(), "q", []Chunk{{N: 1, Body: "x"}}, "es", &buf)
	if err != nil {
		t.Fatal(err)
	}
	if a.Grounded || len(a.Citations) != 0 {
		t.Errorf("answer = %+v", a)
	}
}

type failingWriter struct{}

func (failingWriter) Write([]byte) (int, error) { return 0, errors.New("write failed") }

func TestAnswerStreamWriteError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"Hola\"}}]}\n\n")
		io.WriteString(w, "data: [DONE]\n\n")
	}))
	defer srv.Close()

	c := New(testSettings(srv.URL))
	a, err := c.AnswerStream(context.Background(), "q", []Chunk{{N: 1, Body: "x"}}, "es", failingWriter{})
	if err == nil {
		t.Fatal("se esperaba un error de escritura")
	}
	if a.Text != "Hola" {
		t.Errorf("texto parcial = %q", a.Text)
	}
}

type failingReader struct {
	data []byte
	err  error
}

func (r *failingReader) Read(p []byte) (int, error) {
	if len(r.data) > 0 {
		n := copy(p, r.data)
		r.data = r.data[n:]
		return n, nil
	}
	return 0, r.err
}

func TestConsumeSSEMidStreamError(t *testing.T) {
	var got []string
	r := &failingReader{
		data: []byte("data: {\"choices\":[{\"delta\":{\"content\":\"Hola\"}}]}\n\n"),
		err:  errors.New("boom"),
	}
	err := consumeSSE(r, func(s string) error {
		got = append(got, s)
		return nil
	})
	if err == nil || !strings.Contains(err.Error(), "boom") {
		t.Errorf("err = %v", err)
	}
	if len(got) != 1 || got[0] != "Hola" {
		t.Errorf("deltas = %v", got)
	}
}

func TestConsumeSSEIncomplete(t *testing.T) {
	var got []string
	r := strings.NewReader("data: {\"choices\":[{\"delta\":{\"content\":\"Hola\"}}]}\n\n")
	err := consumeSSE(r, func(s string) error {
		got = append(got, s)
		return nil
	})
	if err == nil || !strings.Contains(err.Error(), "antes de completarse") {
		t.Errorf("err = %v", err)
	}
	if len(got) != 1 || got[0] != "Hola" {
		t.Errorf("deltas = %v", got)
	}
}

func TestConsumeSSEFinishReasonWithoutDone(t *testing.T) {
	var got []string
	r := strings.NewReader("data: {\"choices\":[{\"delta\":{\"content\":\"Hola\"},\"finish_reason\":\"stop\"}]}\n\n")
	err := consumeSSE(r, func(s string) error {
		got = append(got, s)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0] != "Hola" {
		t.Errorf("deltas = %v", got)
	}
}
