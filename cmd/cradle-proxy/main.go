// Command cradle-proxy serves the exposed ports of boxes over HTTP and HTTPS
// (`cradle-proxy serve`). It runs without privileges, and gets the ports, the
// tokens and the connections to boxes from the daemon: on a socket of the same
// host, or from another host through a relay (`cradle-proxy relay`) there.
package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"github.com/spf13/cobra"

	"github.com/makethisright/cradle/internal/applog"
	"github.com/makethisright/cradle/internal/proxy/link"
	"github.com/makethisright/cradle/internal/proxy/tunnel"
)

// version is the release, set at build time like that of cradle.
var version = "dev"

func main() {
	log.SetFlags(0)
	if err := rootCmd().Execute(); err != nil {
		log.Fatal("cradle-proxy: ", err)
	}
}

func rootCmd() *cobra.Command {
	root := &cobra.Command{
		Use:               "cradle-proxy",
		Short:             "Serve the exposed ports of cradle's boxes",
		SilenceErrors:     true,
		PersistentPreRun:  func(cmd *cobra.Command, _ []string) { cmd.SilenceUsage = true },
		CompletionOptions: cobra.CompletionOptions{HiddenDefaultCmd: true},
	}
	root.AddCommand(serveCmd(), relayCmd(), keygenCmd(), pinCmd(), &cobra.Command{
		Use:   "version",
		Short: "Print the release",
		Args:  cobra.NoArgs,
		Run:   func(*cobra.Command, []string) { fmt.Println(version) },
	})
	return root
}

func keygenCmd() *cobra.Command {
	var out string
	var force bool
	cmd := &cobra.Command{
		Use:   "keygen --out <file>",
		Short: "Make a key for a tunnel, and print its pin for the other side",
		Args:  cobra.NoArgs,
		RunE: func(*cobra.Command, []string) error {
			id, err := tunnel.GenerateKeyFile(out, force)
			if err != nil {
				return err
			}
			fmt.Println(id.Pin)
			return nil
		},
	}
	cmd.Flags().StringVar(&out, "out", "", "where to write the private key")
	cmd.Flags().BoolVar(&force, "force", false, "overwrite an existing key")
	cmd.MarkFlagRequired("out")
	return cmd
}

func pinCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "pin <key-file>",
		Short: "Print the pin of a key",
		Args:  cobra.ExactArgs(1),
		RunE: func(_ *cobra.Command, args []string) error {
			id, err := tunnel.LoadIdentity(args[0])
			if err != nil {
				return err
			}
			fmt.Println(id.Pin)
			return nil
		},
	}
}

func relayCmd() *cobra.Command {
	var key, peer string
	var sessions int
	cmd := &cobra.Command{
		Use:   "relay unix:<socket> <host>:<port>",
		Short: "Connect an endpoint of this host's daemon to a proxy on another host",
		Long: `Connects to the --tunnel of a cradle-proxy on another host, which then serves
the endpoint that has <socket>. No port of this host has to be reachable.`,
		Args: cobra.ExactArgs(2),
		RunE: func(_ *cobra.Command, args []string) error {
			socket, err := socketPath(args[0])
			if err != nil {
				return err
			}
			if _, _, err := net.SplitHostPort(args[1]); err != nil {
				return err
			}
			pin, err := tunnel.ParsePin(peer)
			if err != nil {
				return err
			}
			if sessions < 1 {
				return errors.New("--sessions must be at least 1")
			}
			id, err := tunnel.LoadIdentity(key)
			if err != nil {
				return err
			}
			applog.Setup()
			ctx, stop := signalContext()
			defer stop()
			ln := tunnel.Connect(id, args[1], pin, sessions)
			defer context.AfterFunc(ctx, func() { ln.Close() })()
			if err := link.Serve(ln, unixSource(socket)); !errors.Is(err, net.ErrClosed) {
				return err
			}
			return nil
		},
	}
	f := cmd.Flags()
	f.StringVar(&peer, "peer", "", "the pin of the proxy's key, sha256/<base64>")
	f.StringVar(&key, "key", "", "this side's private key (see keygen)")
	f.IntVar(&sessions, "sessions", 2, "how many connections to keep")
	cmd.MarkFlagRequired("peer")
	cmd.MarkFlagRequired("key")
	return cmd
}

func signalContext() (context.Context, context.CancelFunc) {
	return signal.NotifyContext(context.Background(), syscall.SIGTERM, os.Interrupt)
}

func socketPath(s string) (string, error) {
	path, ok := strings.CutPrefix(s, "unix:")
	if !ok || path == "" {
		return "", fmt.Errorf("bad source %q, want unix:<socket>", s)
	}
	return path, nil
}

// unixSource is the daemon's endpoint that has socket.
func unixSource(socket string) link.Source {
	return link.NewClient(func(ctx context.Context) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, "unix", socket)
	})
}
