// multimodal-embed is an ingestion plugin built entirely on the public Go kit.
package plugin

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/The-Vibe-Company/quivr/sdks/go/quivrplugin"
)

func Main() {
	if err := Run(os.Args[1:], nil); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

// Run executes multimodal-embed with command arguments (excluding argv[0]).
// When runCommand is non-empty, configure writes it as run.command instead of
// deriving the standalone executable path from os.Executable.
func Run(args []string, runCommand []string) error {
	// Emit JSON (valid YAML) so a configured space is declared before admission.
	if len(args) == 2 && args[0] == "configure" {
		raw, err := os.ReadFile(args[1])
		if err != nil {
			return fmt.Errorf("cannot read configuration file: %w", err)
		}
		c, err := parseConfiguration(raw)
		if err != nil {
			return err
		}
		command := runCommand
		if len(command) == 0 {
			exe, err := os.Executable()
			if err != nil {
				return err
			}
			command = []string{exe}
		}
		body, err := c.manifest(command)
		if err != nil {
			return err
		}
		_, err = os.Stdout.Write(append(body, '\n'))
		return err
	}
	if len(args) != 0 {
		return fmt.Errorf("usage: multimodal-embed [configure configuration.json]")
	}
	logger := slog.New(slog.NewJSONHandler(os.Stderr, nil))
	p, err := quivrplugin.New("", quivrplugin.WithLogger(logger))
	if err != nil {
		return err
	}
	// Reconstruct the settings from the generated configuration's const values.
	var schema struct {
		Properties map[string]struct {
			Const json.RawMessage `json:"const"`
		} `json:"properties"`
	}
	if p.Manifest().Configuration == nil || p.Manifest().Ingestion == nil {
		return fmt.Errorf("generate a manifest with configure first")
	}
	if err := json.Unmarshal(p.Manifest().Configuration.Schema, &schema); err != nil {
		return err
	}
	fields := map[string]json.RawMessage{}
	for k, v := range schema.Properties {
		fields[k] = v.Const
	}
	raw, _ := json.Marshal(fields)
	c, err := parseConfiguration(raw)
	if err != nil {
		return err
	}
	space, ok := p.Manifest().Ingestion.Spaces[c.spaceID()]
	if !ok || space.Dimensions != c.Dimensions || space.Model != c.Model || space.Metric != c.Metric {
		return fmt.Errorf("manifest space differs from configuration; regenerate it")
	}
	ingester := newIngester(c, os.Getenv("EMBED_API_KEY"), logger)
	if tokenizer, ok := ingester.tokenizer.(*localTokenizer); ok {
		defer tokenizer.Close()
		<-tokenizer.ready // Complete parallel helper startup before serving requests.
	}
	if err := ingester.localQueries(context.Background(), os.Getenv("QUIVR_HOSTED_QUERY_URL")); err != nil {
		return err
	}
	if ingester.queries != nil {
		if tokenizer, ok := ingester.tokenizer.(*localTokenizer); ok {
			tokenizer.warmQuery(context.Background())
		}
	}
	if err := p.Ingestion(ingester); err != nil {
		return err
	}
	return serve(p)
}

// serve runs p like quivrplugin.Plugin.Serve, with laneHandler in front so
// the engine's priorityHeader reaches provider calls.
func serve(p *quivrplugin.Plugin) error {
	handler, err := p.Handler()
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	host, port := os.Getenv(quivrplugin.EnvHost), os.Getenv(quivrplugin.EnvPort)
	if host == "" {
		host = "127.0.0.1"
	}
	if port == "" {
		port = "8080"
	}
	ln, err := net.Listen("tcp", net.JoinHostPort(host, port))
	if err != nil {
		return err
	}
	server := &http.Server{Handler: laneHandler(handler), ReadHeaderTimeout: 10 * time.Second, IdleTimeout: quivrplugin.DefaultIdleTimeout}
	errs := make(chan error, 1)
	go func() { errs <- server.Serve(ln) }()
	select {
	case err := <-errs:
		return err
	case <-ctx.Done():
		shutdown, cancel := context.WithTimeout(context.Background(), quivrplugin.DefaultShutdownTimeout)
		defer cancel()
		err := server.Shutdown(shutdown)
		<-errs
		return err
	}
}
