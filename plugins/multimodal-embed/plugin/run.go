// multimodal-embed is an ingestion plugin built entirely on the public Go kit.
package plugin

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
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
	manifestPath := os.Getenv(quivrplugin.EnvManifest)
	if manifestPath == "" {
		manifestPath = "quivr-plugin.yaml"
	}
	p, err := quivrplugin.New(manifestPath, quivrplugin.WithLogger(logger))
	if err != nil {
		return err
	}
	if p.Manifest().Configuration == nil || p.Manifest().Ingestion == nil {
		return fmt.Errorf("generate a manifest with configure first")
	}
	c, err := runtimeConfiguration(p.Manifest().Configuration.Schema, manifestPath)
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

// Semantic settings always come from the manifest. Older manifests also
// carry execution constants and continue to start without a local file.
func runtimeConfiguration(raw json.RawMessage, manifestPath string) (configuration, error) {
	var schema struct {
		Properties map[string]struct {
			Const    json.RawMessage `json:"const"`
			Default  json.RawMessage `json:"default"`
			ReadOnly bool            `json:"readOnly"`
		} `json:"properties"`
	}
	if err := json.Unmarshal(raw, &schema); err != nil {
		return configuration{}, err
	}

	fields := map[string]json.RawMessage{}
	hasLocalSettings := false
	for key, property := range schema.Properties {
		switch {
		case len(property.Const) > 0:
			fields[key] = property.Const
		case property.ReadOnly && len(property.Default) > 0:
			fields[key] = property.Default
		}
		hasLocalSettings = hasLocalSettings || property.ReadOnly
	}
	if hasLocalSettings {
		path := os.Getenv("QUIVR_MULTIMODAL_EMBED_CONFIG")
		explicit := path != ""
		if !explicit {
			path = filepath.Join(filepath.Dir(manifestPath), "configuration.json")
		}
		data, err := os.ReadFile(path)
		switch {
		case err == nil:
			var local map[string]json.RawMessage
			if err := json.Unmarshal(data, &local); err != nil || local == nil {
				return configuration{}, fmt.Errorf("local execution configuration must be a JSON object")
			}
			for key, value := range local {
				if schema.Properties[key].ReadOnly {
					if bytes.Equal(value, []byte("null")) {
						return configuration{}, fmt.Errorf("local execution setting %s must not be null", key)
					}
					fields[key] = value
				}
			}
		case explicit || !os.IsNotExist(err):
			return configuration{}, fmt.Errorf("cannot read local execution configuration: %w", err)
		}
	}
	data, err := json.Marshal(fields)
	if err != nil {
		return configuration{}, err
	}
	return parseConfiguration(data)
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
