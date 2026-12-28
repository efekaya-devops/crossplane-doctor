package main

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// The server starts this program again for each tool; in a test that is the
// test binary, so it must be able to act as the program.
func TestMain(m *testing.M) {
	if os.Getenv("XDOC_TEST_AS_PROGRAM") != "" {
		if len(os.Args) > 1 && os.Args[1] == "lint" && os.Getenv("XDOC_TEST_SLOW") != "" {
			time.Sleep(time.Minute)
		}
		main()
		return
	}
	os.Exit(m.Run())
}

type mcpClient struct {
	t   *testing.T
	in  io.WriteCloser
	out *bufio.Scanner
}

func startMCP(t *testing.T, dir string) *mcpClient {
	t.Helper()
	t.Setenv("XDOC_TEST_AS_PROGRAM", "1")
	root, err := realAbs(dir)
	if err != nil {
		t.Fatal(err)
	}
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	s := &mcpServer{dir: root, out: outW, running: map[string]context.CancelFunc{}}
	done := make(chan error, 1)
	go func() { done <- s.serve(inR); outW.Close() }()
	t.Cleanup(func() {
		inW.Close()
		go io.Copy(io.Discard, outR)
		select {
		case err := <-done:
			if err != nil {
				t.Error(err)
			}
		case <-time.After(20 * time.Second):
			t.Error("the server did not stop when its input closed")
		}
	})
	sc := bufio.NewScanner(outR)
	sc.Buffer(nil, 8<<20)
	return &mcpClient{t, inW, sc}
}

func (c *mcpClient) send(msg string) { fmt.Fprintln(c.in, msg) }

func (c *mcpClient) next() map[string]any {
	c.t.Helper()
	if !c.out.Scan() {
		c.t.Fatal("no answer")
	}
	var m map[string]any
	if err := json.Unmarshal(c.out.Bytes(), &m); err != nil {
		c.t.Fatalf("not one JSON message per line: %q", c.out.Text())
	}
	return m
}

func (c *mcpClient) tool(name string, args map[string]any) (string, bool) {
	c.t.Helper()
	b, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 7, "method": "tools/call", "params": map[string]any{"name": name, "arguments": args}})
	c.send(string(b))
	r, ok := c.next()["result"].(map[string]any)
	if !ok {
		c.t.Fatal("no result")
	}
	return r["content"].([]any)[0].(map[string]any)["text"].(string), r["isError"].(bool)
}

func TestMCPHandshake(t *testing.T) {
	c := startMCP(t, "testdata")
	c.send(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18"}}`)
	if r := c.next()["result"].(map[string]any); r["protocolVersion"] != "2025-06-18" {
		t.Errorf("protocol version not kept: %v", r)
	}
	c.send(`{"jsonrpc":"2.0","method":"notifications/initialized"}`)
	c.send(`{"jsonrpc":"2.0","id":2,"method":"tools/list"}`)
	if r := c.next(); r["id"] != 2.0 || len(r["result"].(map[string]any)["tools"].([]any)) != len(mcpTools) {
		t.Errorf("tools/list: %v", r)
	}
	c.send(`{"jsonrpc":"2.0","id":3,"method":"nope"}`)
	if r := c.next(); r["error"] == nil {
		t.Errorf("unknown method accepted: %v", r)
	}
	c.send(`not json`)
	if r := c.next(); r["error"] == nil {
		t.Errorf("invalid JSON accepted: %v", r)
	}
}

func TestMCPTools(t *testing.T) {
	c := startMCP(t, "testdata")
	if text, isErr := c.tool("check_compositions", map[string]any{"path": "bad"}); isErr || !strings.Contains(text, "external-name") {
		t.Errorf("findings must be a normal answer: %v %s", isErr, text)
	}
	good, err := os.ReadFile("testdata/good/composition.yaml")
	if err != nil {
		t.Fatal(err)
	}
	if text, isErr := c.tool("check_compositions", map[string]any{"yaml": string(good)}); isErr {
		t.Errorf("inline YAML: %s", text)
	}
	if text, isErr := c.tool("import_terraform_state", map[string]any{"path": "show.json"}); isErr || !strings.Contains(text, "Observe") {
		t.Errorf("import: %v %s", isErr, text)
	}
	if text, isErr := c.tool("check_provider_upgrade", nil); isErr || !strings.Contains(text, "kind(s) checked") {
		t.Errorf("upgrade: %v %s", isErr, text)
	}
	if text, isErr := c.tool("find_known_failure", map[string]any{"error": "--poll-interval is wrong"}); isErr || !strings.Contains(text, "--poll=1m") {
		t.Errorf("known: %v %s", isErr, text)
	}
	if text, isErr := c.tool("check_compositions", map[string]any{"path": "no-such-dir"}); !isErr {
		t.Errorf("a missing path must be an error: %s", text)
	}
}

func TestMCPStaysInItsDirectory(t *testing.T) {
	dir := t.TempDir()
	outside := t.TempDir()
	if err := os.Symlink(outside, filepath.Join(dir, "link")); err != nil {
		t.Skip(err)
	}
	root, _ := realAbs(dir)
	s := &mcpServer{dir: root}
	for _, p := range []string{"..", "../x", outside, "/", "link"} {
		if got, err := s.path(p); err == nil {
			t.Errorf("%q gave %s", p, got)
		}
	}
	if got, err := s.path(""); err != nil || got != root {
		t.Errorf("empty path: %s %v", got, err)
	}
}

// Whatever an assistant sends, no tool may get a command that changes something.
func TestMCPNeverWrites(t *testing.T) {
	root, _ := realAbs("testdata")
	s := &mcpServer{dir: root, context: "mine"}
	for _, tool := range mcpTools {
		for _, evil := range []string{"--apply", "--fix", "--write-plan=x", "--context=other", "-"} {
			a := toolArgs{"types": []any{evil}}
			for k := range tool.InputSchema["properties"].(map[string]any) {
				if k != "types" && k != "yaml" {
					a[k] = evil
				}
			}
			args, _, err := tool.command(s, a)
			if err != nil {
				continue
			}
			for _, arg := range args {
				if arg == evil && !(tool.Name == "find_known_failure" && evil == "-") {
					t.Errorf("%s passes %q on as an argument of its own: %q", tool.Name, evil, args)
				}
			}
		}
	}
	for _, e := range childEnv([]string{"SLACK_WEBHOOK_URL=https://x", "PATH=/bin"}) {
		if strings.HasPrefix(e, "SLACK_WEBHOOK_URL") {
			t.Error("a question from an assistant would post to Slack")
		}
	}
}

func TestMCPCancelAndPing(t *testing.T) {
	t.Setenv("XDOC_TEST_SLOW", "1")
	c := startMCP(t, "testdata")
	c.send(`{"jsonrpc":"2.0","id":"slow","method":"tools/call","params":{"name":"check_compositions","arguments":{"path":"bad"}}}`)
	c.send(`{"jsonrpc":"2.0","id":2,"method":"ping"}`)
	if r := c.next(); r["id"] != 2.0 {
		t.Fatalf("a slow tool blocks ping: %v", r)
	}
	c.send(`{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":"slow"}}`)
	c.send(`{"jsonrpc":"2.0","id":3,"method":"ping"}`)
	if r := c.next(); r["id"] != 3.0 {
		t.Fatalf("a cancelled request was answered: %v", r)
	} // the cleanup fails when the tool still runs
}

func TestProgressWriter(t *testing.T) {
	var got []string
	w := &progressWriter{line: func(n int, l string) { got = append(got, fmt.Sprint(n, l)) }}
	for _, p := range []string{"one\ntw", "o\nthree"} {
		io.Copy(w, strings.NewReader(p))
	}
	if strings.Join(got, ",") != "1one,2two" || w.buf.String() != "one\ntwo\nthree" {
		t.Errorf("%q %q", got, w.buf.String())
	}
}
