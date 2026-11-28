package main

import (
	"fmt"
	"net"
	"os"

	"github.com/The-Vibe-Company/quivr/sdks/go/quivrplugin"
)

func main() {
	plugin, err := quivrplugin.New("")
	if err == nil {
		err = plugin.Normalizer(imageMetadataPlugin{})
	}
	if err == nil {
		m := plugin.Manifest()
		host, port := os.Getenv(quivrplugin.EnvHost), os.Getenv(quivrplugin.EnvPort)
		if host == "" {
			host = "127.0.0.1"
		}
		if port == "" {
			port = "8080"
		}
		fmt.Fprintf(os.Stderr, "quivr-image-metadata: serving %s@%s (normalizer) on %s\n", m.ID, m.Version, net.JoinHostPort(host, port))
		err = plugin.Serve()
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "quivr-image-metadata:", err)
		os.Exit(1)
	}
}
