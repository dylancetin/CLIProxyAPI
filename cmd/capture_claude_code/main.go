// Command capture_claude_code records the requests a real Claude Code binary
// sends to api.anthropic.com, so the Claude cloaking baseline can be
// re-measured when Anthropic starts requiring a newer client.
//
// Nothing reaches Anthropic. The command mints a throwaway CA, runs a local
// HTTPS CONNECT proxy that terminates TLS for every host, and answers each
// request itself (400 for /v1/messages, 404 otherwise). Claude Code runs with a
// cleared environment, a temporary CLAUDE_CONFIG_DIR and placeholder OAuth
// credentials, so neither real credentials nor ~/.claude/settings.json (which
// may point ANTHROPIC_BASE_URL at this proxy) are involved.
//
// Usage:
//
//	go run ./cmd/capture_claude_code [flags]
//
// Flags:
//
//	--claude       <path>  Claude Code binary (default: resolved "claude" on PATH)
//	--out          <dir>   Output directory (default: "claude-code-capture-<version>")
//	--models       <list>  Comma-separated models to capture
//	--entrypoints  <list>  cli and/or sdk-cli (default: "cli,sdk-cli")
//	--prompt       <text>  Prompt sent on every run (default: "say hi")
//	--wait         <dur>   Longest a single run may take (default: 90s)
//
// The output directory receives requests.json (every captured request with its
// headers in wire order and casing) and summary.md. Compare the capture with the
// cloak by running:
//
//	CLAUDE_CODE_CAPTURE=<out>/requests.json go test ./internal/runtime/executor -run TestClaudeCodeCaptureMatchesCloak -v
//
// See docs/claude-code-cloak-rebaseline.md for the whole procedure.
package main

import (
	"bufio"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"flag"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http/httputil"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/MoeForge/moego/json"
	"github.com/MoeForge/moego/ojson"
	"github.com/MoeForge/moego/regexp"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
)

const defaultModels = "claude-fable-5-2,claude-fable-5-1,claude-opus-5-5,claude-sonnet-5-5,claude-sonnet-5,claude-haiku-5-5"

// capturedRequest is one request as Claude Code put it on the wire.
type capturedRequest struct {
	Run     string      `json:"run"`
	Seq     int         `json:"seq"`
	Host    string      `json:"host"`
	Method  string      `json:"method"`
	Target  string      `json:"target"`
	Headers [][2]string `json:"headers"`
	Body    string      `json:"body"`
}

func (r capturedRequest) header(name string) string {
	for _, h := range r.Headers {
		if strings.EqualFold(h[0], name) {
			return h[1]
		}
	}
	return ""
}

// isMainMessages reports a /v1/messages call carrying a system prompt, which
// is the main-thread request the cloak imitates (the quota probe has none).
func (r capturedRequest) isMainMessages() bool {
	return r.isMessages() && ojson.Get(r.Body, "system").Exists()
}

func (r capturedRequest) isMessages() bool {
	return r.Method == "POST" && strings.HasPrefix(r.Target, "/v1/messages") && !strings.Contains(r.Target, "count_tokens")
}

type recorder struct {
	mu       sync.Mutex
	run      string
	requests []capturedRequest
	mainSeen chan struct{}
}

func (rec *recorder) startRun(run string) <-chan struct{} {
	rec.mu.Lock()
	defer rec.mu.Unlock()
	rec.run = run
	rec.mainSeen = make(chan struct{})
	return rec.mainSeen
}

func (rec *recorder) add(r capturedRequest) {
	rec.mu.Lock()
	defer rec.mu.Unlock()
	r.Run = rec.run
	r.Seq = len(rec.requests)
	rec.requests = append(rec.requests, r)
	if r.isMainMessages() && rec.mainSeen != nil {
		close(rec.mainSeen)
		rec.mainSeen = nil
	}
}

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "capture_claude_code:", err)
		os.Exit(1)
	}
}

func run() error {
	claudeBin := flag.String("claude", "", "Claude Code binary (default: resolved \"claude\" on PATH)")
	outDir := flag.String("out", "", "output directory (default: claude-code-capture-<version>)")
	modelsFlag := flag.String("models", defaultModels, "comma-separated models to capture")
	entrypointsFlag := flag.String("entrypoints", "cli,sdk-cli", "entrypoints to capture: cli and/or sdk-cli")
	prompt := flag.String("prompt", "say hi", "prompt sent on every run")
	wait := flag.Duration("wait", 90*time.Second, "longest a single run may take")
	flag.Parse()

	bin, err := resolveClaudeBinary(*claudeBin)
	if err != nil {
		return err
	}
	version, err := claudeVersion(bin)
	if err != nil {
		return err
	}
	if *outDir == "" {
		*outDir = "claude-code-capture-" + version
	}
	if err = os.MkdirAll(*outDir, 0o755); err != nil {
		return fmt.Errorf("create output directory: %w", err)
	}
	scratch, err := os.MkdirTemp("", "capture-claude-code-")
	if err != nil {
		return fmt.Errorf("create scratch directory: %w", err)
	}
	defer func() {
		if errRemove := os.RemoveAll(scratch); errRemove != nil {
			fmt.Fprintln(os.Stderr, "remove scratch directory:", errRemove)
		}
	}()

	ca, err := newCertAuthority()
	if err != nil {
		return err
	}
	caPath := filepath.Join(scratch, "ca.pem")
	if err = os.WriteFile(caPath, ca.certPEM, 0o600); err != nil {
		return fmt.Errorf("write CA: %w", err)
	}

	rec := &recorder{}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return fmt.Errorf("listen: %w", err)
	}
	defer func() { _ = ln.Close() }()
	go serveProxy(ln, ca, rec)
	proxyURL := "http://" + ln.Addr().String()

	fmt.Fprintf(os.Stderr, "Claude Code %s at %s\n", version, bin)
	var missing []string
	for _, entrypoint := range splitList(*entrypointsFlag) {
		if entrypoint != "cli" && entrypoint != "sdk-cli" {
			return fmt.Errorf("unknown entrypoint %q (want cli or sdk-cli)", entrypoint)
		}
		for _, model := range splitList(*modelsFlag) {
			label := entrypoint + "/" + model
			fmt.Fprintf(os.Stderr, "capturing %s ... ", label)
			ok, errRun := captureRun(rec, label, bin, version, entrypoint, model, *prompt, scratch, proxyURL, caPath, *wait)
			if errRun != nil {
				return fmt.Errorf("%s: %w", label, errRun)
			}
			if ok {
				fmt.Fprintln(os.Stderr, "ok")
			} else {
				fmt.Fprintln(os.Stderr, "no main request before --wait elapsed")
				missing = append(missing, label)
			}
		}
	}

	rec.mu.Lock()
	requests := append([]capturedRequest(nil), rec.requests...)
	rec.mu.Unlock()
	raw, err := json.MarshalIndent(requests, "", " ")
	if err != nil {
		return fmt.Errorf("encode requests: %w", err)
	}
	if err = os.WriteFile(filepath.Join(*outDir, "requests.json"), raw, 0o644); err != nil {
		return fmt.Errorf("write requests.json: %w", err)
	}
	if err = os.WriteFile(filepath.Join(*outDir, "summary.md"), []byte(summarize(version, requests, missing)), 0o644); err != nil {
		return fmt.Errorf("write summary.md: %w", err)
	}
	fmt.Fprintf(os.Stderr, "wrote %s and %s\n", filepath.Join(*outDir, "requests.json"), filepath.Join(*outDir, "summary.md"))
	if len(missing) > 0 {
		return fmt.Errorf("no main request captured for %s", strings.Join(missing, ", "))
	}
	return nil
}

func resolveClaudeBinary(path string) (string, error) {
	if path == "" {
		found, err := exec.LookPath("claude")
		if err != nil {
			return "", fmt.Errorf("find claude on PATH (or pass --claude): %w", err)
		}
		path = found
	}
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		return "", fmt.Errorf("resolve %s: %w", path, err)
	}
	return resolved, nil
}

var claudeVersionPattern = regexp.MustCompile(`\d+\.\d+\.\d+`)

func claudeVersion(bin string) (string, error) {
	cmd := exec.Command(bin, "--version")
	cmd.Env = []string{"HOME=" + os.Getenv("HOME"), "PATH=" + os.Getenv("PATH")}
	out, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("%s --version: %w", bin, err)
	}
	version := claudeVersionPattern.FindString(string(out))
	if version == "" {
		return "", fmt.Errorf("no version in %q", strings.TrimSpace(string(out)))
	}
	return version, nil
}

// captureRun runs one entrypoint/model pair against the proxy and stops the
// process once its main-thread request was recorded.
func captureRun(rec *recorder, label, bin, version, entrypoint, model, prompt, scratch, proxyURL, caPath string, wait time.Duration) (bool, error) {
	runDir, err := os.MkdirTemp(scratch, "run-")
	if err != nil {
		return false, err
	}
	configDir := filepath.Join(runDir, "config")
	workDir := filepath.Join(runDir, "work")
	for _, dir := range []string{configDir, workDir} {
		if err = os.MkdirAll(dir, 0o700); err != nil {
			return false, err
		}
	}
	if err = writeFakeClaudeConfig(configDir, workDir, version); err != nil {
		return false, err
	}

	var cmd *exec.Cmd
	if entrypoint == "sdk-cli" {
		cmd = exec.Command(bin, "-p", prompt, "--model", model)
	} else {
		// The interactive cli entrypoint needs a terminal; script(1) provides one.
		if runtime.GOOS == "darwin" {
			cmd = exec.Command("script", "-q", "/dev/null", bin, prompt, "--model", model)
		} else {
			cmd = exec.Command("script", "-qfc", shellQuote(bin, prompt, "--model", model), "/dev/null")
		}
	}
	cmd.Dir = workDir
	cmd.Env = []string{
		"HOME=" + os.Getenv("HOME"),
		"PATH=" + os.Getenv("PATH"),
		"USER=" + os.Getenv("USER"),
		"SHELL=/bin/bash",
		"TERM=xterm-256color",
		"LANG=en_US.UTF-8",
		"CLAUDE_CONFIG_DIR=" + configDir,
		"HTTPS_PROXY=" + proxyURL,
		"https_proxy=" + proxyURL,
		"NODE_EXTRA_CA_CERTS=" + caPath,
	}
	logFile, err := os.Create(filepath.Join(runDir, "output.log"))
	if err != nil {
		return false, err
	}
	defer func() { _ = logFile.Close() }()
	cmd.Stdout = logFile
	cmd.Stderr = logFile
	prepareProcessGroup(cmd)

	mainSeen := rec.startRun(label)
	if err = cmd.Start(); err != nil {
		return false, fmt.Errorf("start claude: %w", err)
	}
	exited := make(chan struct{})
	go func() {
		_ = cmd.Wait()
		close(exited)
	}()

	ok := false
	select {
	case <-mainSeen:
		ok = true
		// Let requests fired alongside the main turn land before stopping.
		select {
		case <-exited:
		case <-time.After(2 * time.Second):
		}
	case <-exited:
	case <-time.After(wait):
	}
	killProcessGroup(cmd)
	<-exited
	return ok, nil
}

func writeFakeClaudeConfig(configDir, workDir, version string) error {
	expiresAt := time.Now().Add(72 * time.Hour).UnixMilli()
	credentials := map[string]any{"claudeAiOauth": map[string]any{
		"accessToken":      "sk-ant-oat01-capture-placeholder",
		"refreshToken":     "sk-ant-ort01-capture-placeholder",
		"expiresAt":        expiresAt,
		"scopes":           []string{"user:inference", "user:profile", "user:sessions:claude_code"},
		"subscriptionType": "max",
		"rateLimitTier":    "default_claude_max_20x",
	}}
	state := map[string]any{
		"hasCompletedOnboarding": true,
		"lastOnboardingVersion":  version,
		"theme":                  "dark",
		"numStartups":            5,
		"oauthAccount": map[string]any{
			"accountUuid":      "00000000-0000-4000-8000-000000000001",
			"emailAddress":     "capture@example.com",
			"organizationUuid": "00000000-0000-4000-8000-000000000002",
			"organizationRole": "admin",
			"billingType":      "stripe_subscription",
		},
		"projects": map[string]any{workDir: map[string]any{
			"hasTrustDialogAccepted":        true,
			"hasCompletedProjectOnboarding": true,
			"allowedTools":                  []string{},
		}},
	}
	for name, value := range map[string]any{".credentials.json": credentials, ".claude.json": state} {
		raw, err := json.Marshal(value)
		if err != nil {
			return err
		}
		if err = os.WriteFile(filepath.Join(configDir, name), raw, 0o600); err != nil {
			return err
		}
	}
	return nil
}

func shellQuote(args ...string) string {
	quoted := make([]string, len(args))
	for i, arg := range args {
		quoted[i] = "'" + strings.ReplaceAll(arg, "'", `'\''`) + "'"
	}
	return strings.Join(quoted, " ")
}

func splitList(value string) []string {
	var out []string
	for _, item := range strings.Split(value, ",") {
		if item = strings.TrimSpace(item); item != "" {
			out = append(out, item)
		}
	}
	return out
}

// certAuthority mints a leaf certificate for whatever host the client asks for.
type certAuthority struct {
	cert    *x509.Certificate
	key     *ecdsa.PrivateKey
	certPEM []byte
	mu      sync.Mutex
	leaves  map[string]*tls.Certificate
}

func newCertAuthority() (*certAuthority, error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, fmt.Errorf("generate CA key: %w", err)
	}
	now := time.Now()
	template := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "capture_claude_code throwaway CA"},
		NotBefore:             now.Add(-time.Hour),
		NotAfter:              now.Add(24 * time.Hour),
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature,
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		return nil, fmt.Errorf("create CA: %w", err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		return nil, err
	}
	return &certAuthority{
		cert:    cert,
		key:     key,
		certPEM: pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}),
		leaves:  map[string]*tls.Certificate{},
	}, nil
}

func (ca *certAuthority) leaf(host string) (*tls.Certificate, error) {
	ca.mu.Lock()
	defer ca.mu.Unlock()
	if leaf, ok := ca.leaves[host]; ok {
		return leaf, nil
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, err
	}
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 62))
	if err != nil {
		return nil, err
	}
	now := time.Now()
	template := &x509.Certificate{
		SerialNumber: serial,
		Subject:      pkix.Name{CommonName: host},
		DNSNames:     []string{host},
		NotBefore:    now.Add(-time.Hour),
		NotAfter:     now.Add(24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, template, ca.cert, &key.PublicKey, ca.key)
	if err != nil {
		return nil, err
	}
	leaf := &tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}
	ca.leaves[host] = leaf
	return leaf, nil
}

func serveProxy(ln net.Listener, ca *certAuthority, rec *recorder) {
	for {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		go handleProxyConn(conn, ca, rec)
	}
}

// bufferedConn keeps bytes already buffered while reading the CONNECT request.
type bufferedConn struct {
	net.Conn
	r *bufio.Reader
}

func (c *bufferedConn) Read(p []byte) (int, error) { return c.r.Read(p) }

func handleProxyConn(conn net.Conn, ca *certAuthority, rec *recorder) {
	defer func() { _ = conn.Close() }()
	br := bufio.NewReader(conn)
	requestLine, err := readLine(br)
	if err != nil {
		return
	}
	fields := strings.Fields(requestLine)
	if len(fields) < 2 || fields[0] != "CONNECT" {
		_, _ = io.WriteString(conn, "HTTP/1.1 405 Method Not Allowed\r\nContent-Length: 0\r\n\r\n")
		return
	}
	host := fields[1]
	if h, _, errSplit := net.SplitHostPort(host); errSplit == nil {
		host = h
	}
	for {
		line, errLine := readLine(br)
		if errLine != nil {
			return
		}
		if line == "" {
			break
		}
	}
	if _, err = io.WriteString(conn, "HTTP/1.1 200 Connection Established\r\n\r\n"); err != nil {
		return
	}
	tlsConn := tls.Server(&bufferedConn{Conn: conn, r: br}, &tls.Config{
		NextProtos: []string{"http/1.1"},
		GetCertificate: func(hello *tls.ClientHelloInfo) (*tls.Certificate, error) {
			name := hello.ServerName
			if name == "" {
				name = host
			}
			return ca.leaf(name)
		},
	})
	serveHTTP(tlsConn, host, rec)
}

// serveHTTP reads HTTP/1.1 requests by hand so header order and casing stay
// exactly as sent; net/http would canonicalise both.
func serveHTTP(conn net.Conn, host string, rec *recorder) {
	br := bufio.NewReader(conn)
	for {
		requestLine, err := readLine(br)
		if err != nil || requestLine == "" {
			return
		}
		fields := strings.Fields(requestLine)
		if len(fields) < 2 {
			return
		}
		req := capturedRequest{Host: host, Method: fields[0], Target: fields[1]}
		for {
			line, errLine := readLine(br)
			if errLine != nil {
				return
			}
			if line == "" {
				break
			}
			name, value, _ := strings.Cut(line, ":")
			req.Headers = append(req.Headers, [2]string{strings.TrimSpace(name), strings.TrimSpace(value)})
		}
		var body []byte
		if length := req.header("Content-Length"); length != "" {
			n, errAtoi := strconv.Atoi(length)
			if errAtoi != nil {
				return
			}
			body = make([]byte, n)
			if _, err = io.ReadFull(br, body); err != nil {
				return
			}
		} else if strings.EqualFold(req.header("Transfer-Encoding"), "chunked") {
			if body, err = io.ReadAll(httputil.NewChunkedReader(br)); err != nil {
				return
			}
			for { // trailer section
				line, errLine := readLine(br)
				if errLine != nil {
					return
				}
				if line == "" {
					break
				}
			}
		}
		req.Body = string(body)
		rec.add(req)

		status, payload := "404 Not Found", `{"error":"capture_claude_code"}`
		if req.isMessages() {
			status = "400 Bad Request"
			payload = `{"type":"error","error":{"type":"invalid_request_error","message":"capture_claude_code"}}`
		}
		response := "HTTP/1.1 " + status + "\r\nContent-Type: application/json\r\nContent-Length: " +
			strconv.Itoa(len(payload)) + "\r\nConnection: keep-alive\r\n\r\n" + payload
		if _, err = io.WriteString(conn, response); err != nil {
			return
		}
	}
}

func readLine(br *bufio.Reader) (string, error) {
	line, err := br.ReadString('\n')
	if err != nil && !(errors.Is(err, io.EOF) && line != "") {
		return "", err
	}
	return strings.TrimRight(line, "\r\n"), nil
}

// summarize renders the fields that drive the cloak for every captured
// /v1/messages request.
func summarize(version string, requests []capturedRequest, missing []string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "# Claude Code %s capture\n\n", version)
	fmt.Fprintf(&b, "Proxy cloak baseline: %s\n\n", helps.DefaultClaudeVersion(nil))
	if len(missing) > 0 {
		fmt.Fprintf(&b, "Missing main requests: %s\n\n", strings.Join(missing, ", "))
	}
	for _, req := range requests {
		if !req.isMessages() {
			continue
		}
		kind := "main"
		if !req.isMainMessages() {
			kind = "auxiliary (no system prompt)"
		}
		fmt.Fprintf(&b, "## %s: %s %s\n\n", req.Run, ojson.Get(req.Body, "model").String(), kind)
		b.WriteString("Headers in wire order:\n\n```\n")
		for _, h := range req.Headers {
			value := h[1]
			if strings.EqualFold(h[0], "Authorization") {
				value = "<placeholder>"
			}
			fmt.Fprintf(&b, "%s: %s\n", h[0], value)
		}
		b.WriteString("```\n\n")
		if billing := ojson.Get(req.Body, "system.0.text").String(); strings.HasPrefix(billing, "x-anthropic-billing-header:") {
			fmt.Fprintf(&b, "Billing: `%s`\n\n", billing)
		}
		if system := ojson.Get(req.Body, "system"); system.IsArray() {
			b.WriteString("System blocks:\n\n")
			for i, block := range system.Array() {
				text := block.Get("text").String()
				preview := strings.ReplaceAll(text, "\n", " ")
				if len(preview) > 90 {
					preview = preview[:90] + "..."
				}
				fmt.Fprintf(&b, "%d. %d chars, cache_control=%s: %s\n", i, len(text), block.Get("cache_control").Raw, preview)
			}
			b.WriteString("\n")
		}
		var keys []string
		ojson.Parse(req.Body).ForEach(func(key, value ojson.Result) bool {
			switch key.String() {
			case "messages", "system", "tools", "safeguards", "metadata":
				keys = append(keys, key.String()+"=<omitted>")
			default:
				keys = append(keys, key.String()+"="+value.Raw)
			}
			return true
		})
		sort.Strings(keys)
		b.WriteString("Body fields:\n\n```\n" + strings.Join(keys, "\n") + "\n```\n\n")
		var messageShape []string
		ojson.Get(req.Body, "messages").ForEach(func(_, msg ojson.Result) bool {
			blocks := msg.Get("content")
			count := 1
			if blocks.IsArray() {
				count = len(blocks.Array())
			}
			messageShape = append(messageShape, fmt.Sprintf("%s(%d)", msg.Get("role").String(), count))
			return true
		})
		fmt.Fprintf(&b, "Messages: %s\n\n", strings.Join(messageShape, ", "))
	}
	return b.String()
}
