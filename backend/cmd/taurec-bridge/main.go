// Command taurec-bridge runs the assistant's model loop for the τ-Rec runner
// in eval/taurec. It reads run and tool_result messages on stdin and writes
// tool_call and done messages on stdout, one JSON object per line, as the
// bridge protocol in eval/taurec/README.md defines. Logs go to stderr.
//
// Usage:
//
//	go run ./cmd/taurec-bridge --clarify off
//	go run ./cmd/taurec-bridge --clarify on --model qwen3:8b
//	go run ./cmd/taurec-bridge --clarify on --policy ../eval/taurec/policies/ask-when-eligible.json
//
// The model must be served on loopback, so benchmark prompts never leave the
// machine and the runs cost nothing.
package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"time"

	"github.com/harshilc/cinematch-backend/assistant"
	"github.com/harshilc/cinematch-backend/llm"
)

func main() {
	if err := run(os.Args[1:], os.Stdin, os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, "taurec-bridge:", err)
		os.Exit(1)
	}
}

func run(args []string, stdin io.Reader, stdout io.Writer) error {
	fs := flag.NewFlagSet("taurec-bridge", flag.ContinueOnError)
	baseURL := fs.String("base-url", "http://localhost:11434/v1", "OpenAI-compatible endpoint on loopback")
	model := fs.String("model", "qwen3:8b", "model name")
	effort := fs.String("reasoning-effort", "none", `reasoning_effort to send; "none" turns thinking off, "" sends nothing`)
	temperature := fs.Float64("temperature", 0, "sampling temperature")
	maxTokens := fs.Int("max-tokens", 800, "max tokens per completion")
	timeout := fs.Duration("timeout", 3*time.Minute, "timeout per model call")
	clarify := fs.String("clarify", "off", "clarify policy: off, shadow or on")
	weights := fs.String("policy", "", "clarify policy weights file; empty uses the embedded clarify-v0")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if err := requireLoopback(*baseURL); err != nil {
		return err
	}
	mode, err := assistant.ParseClarifyMode(*clarify)
	if err != nil {
		return err
	}
	client := llm.NewClient(llm.Config{
		BaseURL: *baseURL, Model: *model, ReasoningEffort: *effort,
		Temperature: *temperature, MaxTokens: *maxTokens, Timeout: *timeout,
	})
	agent := assistant.New(client, nil, nil, nil).WithClarifyPolicy(mode)
	if *weights != "" {
		raw, err := os.ReadFile(*weights)
		if err != nil {
			return err
		}
		policy, err := assistant.ParseClarifyPolicy(raw)
		if err != nil {
			return err
		}
		agent.WithClarifyWeights(policy)
	}

	// Ctrl-C keeps its default and stops the process: serve blocks on stdin,
	// so a caught signal could not end it.
	return serve(context.Background(), agent, stdin, stdout)
}

// requireLoopback rejects a model endpoint off this machine.
func requireLoopback(raw string) error {
	u, err := url.Parse(raw)
	if err != nil || u.Hostname() == "" {
		return fmt.Errorf("base URL %q is not a URL", raw)
	}
	host := u.Hostname()
	if host == "localhost" {
		return nil
	}
	if ip := net.ParseIP(host); ip != nil && ip.IsLoopback() {
		return nil
	}
	return fmt.Errorf("base URL host %q is not loopback", host)
}
