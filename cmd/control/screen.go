package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"

	"github.com/koltyakov/control/internal/client"
	"github.com/koltyakov/control/internal/model"
	"github.com/koltyakov/control/internal/screen"
)

const screenUsage = "usage: control screen host NODE | control screen view NODE [--listen 127.0.0.1:0] | control screen run NODE -- COMMAND [ARG...]"

// screenFront separates the commands from how each client reaches the worker.
type screenFront struct {
	stderr io.Writer
	pin    func(ctx context.Context, node string) (context.Context, error)
	run    func(ctx context.Context, node string, request screen.Request) error
	view   func(spec client.ScreenViewSpec) error
}

func screenCLI(ctx context.Context, c client.Client, args []string) error {
	return screenFront{
		stderr: os.Stderr,
		pin:    c.PinTarget,
		run: func(ctx context.Context, node string, request screen.Request) error {
			return callPrint(ctx, c, node, "screen.run", request)
		},
		view: func(spec client.ScreenViewSpec) error {
			forward, err := c.StartScreenView(ctx, spec)
			if err != nil {
				return err
			}
			defer func() { _ = c.StopForward(forward.Info().ID) }()
			fmt.Println(forward.Info().URL)
			fmt.Fprintln(os.Stderr, "Live screen with full input. The link admits any browser on this computer. Ctrl+C closes this view, not the worker's screen host.")
			select {
			case <-ctx.Done():
				return nil
			case <-forward.Done():
				if message := forward.Info().LastError; message != "" {
					return errors.New(message)
				}
				return nil
			}
		},
	}.command(ctx, args)
}

func (s screenFront) command(ctx context.Context, args []string) error {
	if len(args) < 2 {
		return errors.New(screenUsage)
	}
	node := args[1]
	switch args[0] {
	case "host":
		f := flag.NewFlagSet("screen host", flag.ContinueOnError)
		if err := f.Parse(args[2:]); err != nil {
			return err
		}
		if f.NArg() != 0 {
			return errors.New(screenUsage)
		}
		// Both steps belong to one machine, even if its name moves in between.
		ctx, err := s.pin(ctx, node)
		if err != nil {
			return err
		}
		for _, command := range [][]string{{"start"}, {"direct", "on"}} {
			if err := s.run(ctx, node, screen.Request{Args: command}); err != nil {
				return err
			}
		}
		_, _ = fmt.Fprintf(s.stderr, "TailRemote now also listens on every network interface of %s, protected by its own access code.\nOpen the screen: control screen view %s\nStop sharing:    control screen run %s -- direct off, then control screen run %s -- stop\n", node, node, node, node)
		return nil
	case "run":
		f := flag.NewFlagSet("screen run", flag.ContinueOnError)
		if err := f.Parse(args[2:]); err != nil {
			return err
		}
		request := screen.Request{Args: f.Args()}
		if _, err := screen.Decode(model.JSON(request)); err != nil {
			return err
		}
		return s.run(ctx, node, request)
	case "view":
		f := flag.NewFlagSet("screen view", flag.ContinueOnError)
		listen := f.String("listen", "127.0.0.1:0", "local loopback listener")
		if err := f.Parse(args[2:]); err != nil {
			return err
		}
		if f.NArg() != 0 {
			return errors.New(screenUsage)
		}
		return s.view(client.ScreenViewSpec{Node: node, Listen: *listen})
	}
	return errors.New(screenUsage)
}
