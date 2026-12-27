package main

import (
	"context"
	"errors"
	"os"
	"runtime"
	"time"

	"golang.org/x/term"
)

var errPromptInterrupted = errors.New("interrupted")

// readHidden reads a line from the terminal f without echoing it. main turns
// interrupts into cancellation of ctx, which cannot end a blocked terminal
// read, so an interruption restores the terminal and abandons the read. The
// caller must then return without using or closing f: closing a terminal can
// wait for the read that is still blocked on it.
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

// awaitPrompt runs read until it returns or ctx ends. abandoned reports that
// read is still blocked.
func awaitPrompt(ctx context.Context, read func() ([]byte, error)) (value []byte, abandoned bool, err error) {
	type answer struct {
		value []byte
		err   error
	}
	answers := make(chan answer, 1)
	go func() {
		value, err := read()
		answers <- answer{value, err}
	}()
	select {
	case <-ctx.Done():
		return nil, true, errPromptInterrupted
	case got := <-answers:
		if runtime.GOOS == "windows" {
			// Ctrl-C also ends a console read there, which then looks like a
			// short answer. Give the interrupt time to cancel ctx.
			select {
			case <-ctx.Done():
			case <-time.After(100 * time.Millisecond):
			}
		}
		if ctx.Err() != nil {
			clear(got.value)
			return nil, false, errPromptInterrupted
		}
		return got.value, false, got.err
	}
}
