// Command keysbridge runs on the Raspberry Pi next to the keys board and
// joins one TCP connection from the KVM to the board's serial port, bytes
// in both directions, unchanged. It sends nothing of its own, so the
// board's 500ms silence rule still releases every key when the KVM or the
// link dies.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/netip"
	"os"
	"os/signal"
	"syscall"

	"neokvm/internal/keysbridge"
	kp "neokvm/internal/keysproto"
)

type config struct {
	listen    string
	peer      netip.Addr
	serialDev string
}

func parseFlags(args []string, stderr io.Writer) (config, error) {
	var c config
	var peer string
	fs := flag.NewFlagSet("keysbridge", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.StringVar(&c.listen, "listen", "", "address to listen on, such as 10.0.0.1:7000 (required, no wildcard)")
	fs.StringVar(&peer, "peer", "", "the only IP address allowed to connect (required)")
	fs.StringVar(&c.serialDev, "serial-dev", "/dev/serial0", "serial device of the keys board")
	if err := fs.Parse(args); err != nil {
		return c, err
	}
	if fs.NArg() > 0 {
		return c, fmt.Errorf("unexpected argument %q", fs.Arg(0))
	}
	if c.listen == "" {
		return c, errors.New("--listen is required")
	}
	if err := keysbridge.CheckListen(c.listen); err != nil {
		return c, err
	}
	ip, err := keysbridge.ParsePeer(peer)
	if err != nil {
		return c, err
	}
	c.peer = ip
	if c.serialDev == "" {
		return c, errors.New("--serial-dev is empty")
	}
	return c, nil
}

func main() {
	cfg, err := parseFlags(os.Args[1:], os.Stderr)
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			os.Exit(0)
		}
		fmt.Fprintln(os.Stderr, "keysbridge:", err)
		os.Exit(2)
	}
	lg := log.New(os.Stderr, "keysbridge: ", log.LstdFlags)

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	ln, err := net.Listen("tcp", cfg.listen)
	if err != nil {
		lg.Printf("listen: %v", err)
		os.Exit(1)
	}
	lg.Printf("start: listening on %s, peer %s, serial %s", ln.Addr(), cfg.peer, cfg.serialDev)

	err = keysbridge.Run(ctx, keysbridge.Config{
		Listener: ln,
		Peer:     cfg.peer,
		Open:     func() (io.ReadWriteCloser, error) { return kp.OpenSerial(cfg.serialDev) },
		Device:   cfg.serialDev,
		Log:      lg,
	})
	if err != nil {
		lg.Print(err)
		os.Exit(1)
	}
}
