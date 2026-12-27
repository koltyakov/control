//go:build !windows

package main

import (
	"context"
	"errors"
	"io"
	"os"
	"time"

	"golang.org/x/term"
)

// An interrupt cancels ctx but cannot end a blocked terminal read. Restore
// the terminal here if ReadPassword is still waiting for input.
func readHidden(ctx context.Context, f *os.File) ([]byte, error) {
	if ctx.Err() != nil {
		return nil, errPromptInterrupted
	}
	fd := int(f.Fd())
	before, err := term.GetState(fd)
	if err != nil {
		return nil, err
	}
	value, abandoned, err := awaitPrompt(ctx, func() ([]byte, error) { return term.ReadPassword(fd) })
	if !abandoned {
		return value, err
	}
	// Restoring before ReadPassword has turned echo off would leave it off.
	for range 50 {
		if current, stateErr := term.GetState(fd); stateErr != nil || *current != *before {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	return nil, errors.Join(err, term.Restore(fd, before))
}

func readApproval(ctx context.Context, f, _ *os.File) ([]byte, bool, error) {
	return awaitPrompt(ctx, func() ([]byte, error) {
		var b [16]byte
		n, err := f.Read(b[:])
		if errors.Is(err, io.EOF) {
			err = nil
		}
		return b[:n], err
	})
}
