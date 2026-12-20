package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

const (
	testPrinterToken = "test-printer-token"
	testTimeout      = 5 * time.Second
)

// fakeServer provides queued print jobs and records acknowledgements.
type fakeServer struct {
	mu    sync.Mutex
	jobs  []job
	acks  map[string]map[string]string
	token string
}

func (f *fakeServer) handler(t *testing.T) http.Handler {
	t.Helper()

	mux := http.NewServeMux()

	mux.HandleFunc(
		"POST /api/v1/print-agent/jobs/claim",
		func(w http.ResponseWriter, r *http.Request) {
			if !f.authorized(r) {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}

			f.mu.Lock()

			if len(f.jobs) == 0 {
				f.mu.Unlock()
				w.WriteHeader(http.StatusNoContent)
				return
			}

			j := f.jobs[0]
			f.jobs = f.jobs[1:]

			f.mu.Unlock()

			w.Header().Set("Content-Type", "application/json")

			if err := json.NewEncoder(w).Encode(j); err != nil {
				t.Errorf("encode claimed job: %v", err)
			}
		},
	)

	mux.HandleFunc(
		"POST /api/v1/print-agent/jobs/{id}/ack",
		func(w http.ResponseWriter, r *http.Request) {
			if !f.authorized(r) {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}

			id := r.PathValue("id")
			if id == "" {
				http.Error(w, "missing job ID", http.StatusBadRequest)
				return
			}

			r.Body = http.MaxBytesReader(w, r.Body, 64<<10)
			defer r.Body.Close()

			var body map[string]string

			decoder := json.NewDecoder(r.Body)

			if err := decoder.Decode(&body); err != nil {
				http.Error(w, "invalid acknowledgement", http.StatusBadRequest)
				return
			}

			if err := decoder.Decode(new(any)); err != io.EOF {
				http.Error(w, "unexpected JSON content", http.StatusBadRequest)
				return
			}

			switch body["status"] {
			case "printed", "failed":
			default:
				http.Error(w, "invalid job status", http.StatusBadRequest)
				return
			}

			f.mu.Lock()

			if f.acks == nil {
				f.acks = make(map[string]map[string]string)
			}

			f.acks[id] = body

			f.mu.Unlock()

			w.WriteHeader(http.StatusNoContent)
		},
	)

	return mux
}

func (f *fakeServer) authorized(r *http.Request) bool {
	return r.Header.Get("Authorization") == "Printer "+f.token
}

// acknowledgement returns a snapshot without exposing shared mutable state.
func (f *fakeServer) acknowledgement(id string) map[string]string {
	f.mu.Lock()
	defer f.mu.Unlock()

	body, ok := f.acks[id]
	if !ok {
		return nil
	}

	result := make(map[string]string, len(body))

	for key, value := range body {
		result[key] = value
	}

	return result
}

func (f *fakeServer) acknowledgementCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()

	return len(f.acks)
}

func (f *fakeServer) pendingJobs() int {
	f.mu.Lock()
	defer f.mu.Unlock()

	return len(f.jobs)
}

// fakePrinter receives raw TCP payloads using a loopback listener.
//
// Receiving bytes confirms transport behavior only. It does not prove
// that a physical printer successfully produced a ticket or label.
func fakePrinter(t *testing.T) (string, <-chan []byte) {
	t.Helper()

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen for printer connections: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())

	got := make(chan []byte, 4)
	done := make(chan struct{})

	go func() {
		defer close(done)
		defer close(got)

		for {
			conn, err := ln.Accept()
			if err != nil {
				if ctx.Err() == nil {
					t.Errorf("accept printer connection: %v", err)
				}

				return
			}

			data, err := readPrinterPayload(conn)
			if err != nil {
				if ctx.Err() == nil {
					t.Errorf("read printer payload: %v", err)
				}

				continue
			}

			select {
			case got <- data:
			case <-ctx.Done():
				return
			}
		}
	}()

	t.Cleanup(func() {
		cancel()
		_ = ln.Close()

		select {
		case <-done:
		case <-time.After(testTimeout + time.Second):
			t.Error("fake printer did not shut down")
		}
	})

	return ln.Addr().String(), got
}

func readPrinterPayload(conn net.Conn) ([]byte, error) {
	defer conn.Close()

	const maxPayloadBytes = 1 << 20

	if err := conn.SetReadDeadline(
		time.Now().Add(testTimeout),
	); err != nil {
		return nil, err
	}

	data, err := io.ReadAll(
		io.LimitReader(conn, maxPayloadBytes+1),
	)
	if err != nil {
		return nil, err
	}

	if len(data) > maxPayloadBytes {
		return nil, errors.New("printer payload exceeds test limit")
	}

	return data, nil
}

func newTestContext(t *testing.T) context.Context {
	t.Helper()

	ctx, cancel := context.WithTimeout(
		context.Background(),
		testTimeout,
	)

	t.Cleanup(cancel)

	return ctx
}

func assertAcknowledgement(
	t *testing.T,
	f *fakeServer,
	id string,
	wantStatus string,
) map[string]string {
	t.Helper()

	ack := f.acknowledgement(id)

	if ack == nil {
		t.Fatalf("job %q was not acknowledged", id)
	}

	if got := ack["status"]; got != wantStatus {
		t.Fatalf(
			"job %q acknowledgement status = %q, want %q",
			id,
			got,
			wantStatus,
		)
	}

	return ack
}

func assertPrinterPayload(
	t *testing.T,
	prints <-chan []byte,
	want []byte,
) {
	t.Helper()

	timer := time.NewTimer(testTimeout)
	defer timer.Stop()

	select {
	case got, ok := <-prints:
		if !ok {
			t.Fatal("printer stopped before receiving payload")
		}

		if !bytes.Equal(got, want) {
			t.Fatalf(
				"printer payload = %q, want %q",
				got,
				want,
			)
		}

	case <-timer.C:
		t.Fatal("printer did not receive payload before timeout")
	}
}

func TestAgentPrintsAndAcknowledges(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		kind    string
		format  string
		payload []byte
	}{
		{
			name:    "ESC POS ticket",
			kind:    "ticket",
			format:  "escpos",
			payload: []byte("\x1b@A012\nBAR\n"),
		},
		{
			name:    "TSPL label",
			kind:    "label",
			format:  "tspl",
			payload: []byte("PRINT 1,1\r\n"),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			f := &fakeServer{
				token: testPrinterToken,
				acks:  make(map[string]map[string]string),
				jobs: []job{
					{
						ID:       "j1",
						Kind:     tt.kind,
						Format:   tt.format,
						Payload:  base64.StdEncoding.EncodeToString(tt.payload),
						Attempts: 1,
					},
				},
			}

			srv := httptest.NewServer(f.handler(t))
			t.Cleanup(srv.Close)

			addr, prints := fakePrinter(t)

			cfg := Config{
				APIURL:      srv.URL,
				PollSeconds: 1,
				Printers: []PrinterConfig{
					{
						Name:    "Test Printer",
						Token:   testPrinterToken,
						Address: addr,
					},
				},
			}

			if err := cfg.validate(); err != nil {
				t.Fatalf("validate printer configuration: %v", err)
			}

			a := newAgent(cfg)

			handled, err := a.once(
				newTestContext(t),
				cfg.Printers[0],
			)

			if err != nil {
				t.Fatalf("process print job: %v", err)
			}

			if !handled {
				t.Fatal("expected print job to be handled")
			}

			assertPrinterPayload(t, prints, tt.payload)

			assertAcknowledgement(t, f, "j1", "printed")

			if got := f.pendingJobs(); got != 0 {
				t.Errorf("pending jobs = %d, want 0", got)
			}

			if got := f.acknowledgementCount(); got != 1 {
				t.Errorf("acknowledgements = %d, want 1", got)
			}
		})
	}
}

func TestAgentRejectsInvalidBase64Payload(t *testing.T) {
	t.Parallel()

	f := &fakeServer{
		token: testPrinterToken,
		acks:  make(map[string]map[string]string),
		jobs: []job{
			{
				ID:       "invalid-payload",
				Kind:     "ticket",
				Format:   "escpos",
				Payload:  "not base64!",
				Attempts: 1,
			},
		},
	}

	srv := httptest.NewServer(f.handler(t))
	t.Cleanup(srv.Close)

	addr, prints := fakePrinter(t)

	cfg := Config{
		APIURL:      srv.URL,
		PollSeconds: 1,
		Printers: []PrinterConfig{
			{
				Name:    "Bar",
				Token:   testPrinterToken,
				Address: addr,
			},
		},
	}

	if err := cfg.validate(); err != nil {
		t.Fatalf("validate printer configuration: %v", err)
	}

	a := newAgent(cfg)

	handled, processErr := a.once(
		newTestContext(t),
		cfg.Printers[0],
	)

	ack := assertAcknowledgement(
		t,
		f,
		"invalid-payload",
		"failed",
	)

	if !strings.Contains(
		strings.ToLower(ack["error"]),
		"base64",
	) {
		t.Errorf(
			"acknowledgement error = %q, want base64 error",
			ack["error"],
		)
	}

	// The original contract does not establish whether a failed job
	// returns an error after its failure acknowledgement succeeds.
	t.Logf(
		"invalid payload result: handled=%v err=%v",
		handled,
		processErr,
	)

	select {
	case payload, ok := <-prints:
		if ok {
			t.Errorf(
				"invalid payload reached printer: %q",
				payload,
			)
		} else {
			t.Error("fake printer stopped unexpectedly")
		}

	default:
	}

	if got := f.acknowledgementCount(); got != 1 {
		t.Errorf("acknowledgements = %d, want 1", got)
	}
}

func TestAgentEmptyQueue(t *testing.T) {
	t.Parallel()

	f := &fakeServer{
		token: testPrinterToken,
		acks:  make(map[string]map[string]string),
	}

	srv := httptest.NewServer(f.handler(t))
	t.Cleanup(srv.Close)

	addr, prints := fakePrinter(t)

	cfg := Config{
		APIURL:      srv.URL,
		PollSeconds: 1,
		Printers: []PrinterConfig{
			{
				Name:    "Bar",
				Token:   testPrinterToken,
				Address: addr,
			},
		},
	}

	if err := cfg.validate(); err != nil {
		t.Fatalf("validate printer configuration: %v", err)
	}

	a := newAgent(cfg)

	handled, err := a.once(
		newTestContext(t),
		cfg.Printers[0],
	)

	if handled || err != nil {
		t.Fatalf(
			"empty queue: handled=%v err=%v, want false and nil",
			handled,
			err,
		)
	}

	if got := f.acknowledgementCount(); got != 0 {
		t.Errorf("acknowledgements = %d, want 0", got)
	}

	select {
	case payload, ok := <-prints:
		if ok {
			t.Errorf(
				"empty queue unexpectedly printed %q",
				payload,
			)
		} else {
			t.Error("fake printer stopped unexpectedly")
		}

	default:
	}
}

func TestAgentReportsUnreachablePrinter(t *testing.T) {
	t.Parallel()

	f := &fakeServer{
		token: testPrinterToken,
		acks:  make(map[string]map[string]string),
		jobs: []job{
			{
				ID:       "unreachable-printer",
				Kind:     "label",
				Format:   "tspl",
				Payload:  base64.StdEncoding.EncodeToString([]byte("PRINT 1,1\r\n")),
				Attempts: 1,
			},
		},
	}

	srv := httptest.NewServer(f.handler(t))
	t.Cleanup(srv.Close)

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("allocate printer address: %v", err)
	}

	deadAddr := ln.Addr().String()

	if err := ln.Close(); err != nil {
		t.Fatalf("close printer listener: %v", err)
	}

	cfg := Config{
		APIURL:      srv.URL,
		PollSeconds: 1,
		Printers: []PrinterConfig{
			{
				Name:    "Label",
				Token:   testPrinterToken,
				Address: deadAddr,
			},
		},
	}

	if err := cfg.validate(); err != nil {
		t.Fatalf("validate printer configuration: %v", err)
	}

	a := newAgent(cfg)

	handled, processErr := a.once(
		newTestContext(t),
		cfg.Printers[0],
	)

	ack := assertAcknowledgement(
		t,
		f,
		"unreachable-printer",
		"failed",
	)

	if strings.TrimSpace(ack["error"]) == "" {
		t.Error("failed print acknowledgement must include an error")
	}

	t.Logf(
		"unreachable printer result: handled=%v err=%v",
		handled,
		processErr,
	)

	if got := f.acknowledgementCount(); got != 1 {
		t.Errorf("acknowledgements = %d, want 1", got)
	}
}

func TestAgentRejectsUnauthorizedPrinter(t *testing.T) {
	t.Parallel()

	f := &fakeServer{
		token: testPrinterToken,
		acks:  make(map[string]map[string]string),
		jobs: []job{
			{
				ID:       "protected-job",
				Kind:     "ticket",
				Format:   "escpos",
				Payload:  base64.StdEncoding.EncodeToString([]byte("TEST\n")),
				Attempts: 1,
			},
		},
	}

	srv := httptest.NewServer(f.handler(t))
	t.Cleanup(srv.Close)

	addr, prints := fakePrinter(t)

	cfg := Config{
		APIURL:      srv.URL,
		PollSeconds: 1,
		Printers: []PrinterConfig{
			{
				Name:    "Unauthorized Printer",
				Token:   "invalid-test-token",
				Address: addr,
			},
		},
	}

	if err := cfg.validate(); err != nil {
		t.Fatalf("validate printer configuration: %v", err)
	}

	a := newAgent(cfg)

	handled, err := a.once(
		newTestContext(t),
		cfg.Printers[0],
	)

	if !errors.Is(err, errUnauthorized) {
		t.Fatalf(
			"unauthorized printer error = %v, want %v",
			err,
			errUnauthorized,
		)
	}

	if handled {
		t.Error("unauthorized printer must not handle a job")
	}

	if got := f.pendingJobs(); got != 1 {
		t.Errorf("pending jobs = %d, want 1", got)
	}

	if got := f.acknowledgementCount(); got != 0 {
		t.Errorf("acknowledgements = %d, want 0", got)
	}

	select {
	case payload, ok := <-prints:
		if ok {
			t.Errorf(
				"unauthorized printer received payload: %q",
				payload,
			)
		} else {
			t.Error("fake printer stopped unexpectedly")
		}

	default:
	}
}

func TestFakeServerRejectsUnauthorizedAcknowledgement(t *testing.T) {
	t.Parallel()

	f := &fakeServer{
		token: testPrinterToken,
		acks:  make(map[string]map[string]string),
	}

	req := httptest.NewRequest(
		http.MethodPost,
		"/api/v1/print-agent/jobs/j1/ack",
		strings.NewReader(`{"status":"printed"}`),
	)

	req.Header.Set(
		"Authorization",
		"Printer invalid-test-token",
	)

	req.Header.Set("Content-Type", "application/json")

	rec := httptest.NewRecorder()

	f.handler(t).ServeHTTP(rec, req)

	if rec.Code != http.StatusUnauthorized {
		t.Errorf(
			"response status = %d, want %d",
			rec.Code,
			http.StatusUnauthorized,
		)
	}

	if got := f.acknowledgementCount(); got != 0 {
		t.Errorf("acknowledgements = %d, want 0", got)
	}
}

func TestConfigValidation(t *testing.T) {
	t.Parallel()

	validPrinter := PrinterConfig{
		Name:    "Bar",
		Token:   testPrinterToken,
		Address: "127.0.0.1:9100",
	}

	tests := []struct {
		name    string
		cfg     Config
		wantErr bool
	}{
		{
			name: "valid HTTPS API configuration",
			cfg: Config{
				APIURL:      "https://api.example.test",
				PollSeconds: 1,
				Printers:    []PrinterConfig{validPrinter},
			},
		},
		{
			name: "valid local HTTP configuration",
			cfg: Config{
				APIURL:      "http://127.0.0.1:8080",
				PollSeconds: 1,
				Printers:    []PrinterConfig{validPrinter},
			},
		},
		{
			name: "unsupported API scheme",
			cfg: Config{
				APIURL:      "ftp://api.example.test",
				PollSeconds: 1,
				Printers:    []PrinterConfig{validPrinter},
			},
			wantErr: true,
		},
		{
			name: "missing API URL",
			cfg: Config{
				PollSeconds: 1,
				Printers:    []PrinterConfig{validPrinter},
			},
			wantErr: true,
		},
		{
			name: "missing printers",
			cfg: Config{
				APIURL:      "https://api.example.test",
				PollSeconds: 1,
			},
			wantErr: true,
		},
		{
			name: "missing printer port",
			cfg: Config{
				APIURL:      "https://api.example.test",
				PollSeconds: 1,
				Printers: []PrinterConfig{
					{
						Name:    "Bar",
						Token:   testPrinterToken,
						Address: "127.0.0.1",
					},
				},
			},
			wantErr: true,
		},
		{
			name: "missing printer token",
			cfg: Config{
				APIURL:      "https://api.example.test",
				PollSeconds: 1,
				Printers: []PrinterConfig{
					{
						Name:    "Bar",
						Address: "127.0.0.1:9100",
					},
				},
			},
			wantErr: true,
		},
		{
			name: "missing printer address",
			cfg: Config{
				APIURL:      "https://api.example.test",
				PollSeconds: 1,
				Printers: []PrinterConfig{
					{
						Name:  "Bar",
						Token: testPrinterToken,
					},
				},
			},
			wantErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			err := tt.cfg.validate()

			if (err != nil) != tt.wantErr {
				t.Errorf(
					"Config.validate() error = %v, wantErr = %v",
					err,
					tt.wantErr,
				)
			}
		})
	}
}
