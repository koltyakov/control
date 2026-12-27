package main

import (
	"context"
	"errors"
	"io"
	"os"

	"golang.org/x/sys/windows"
)

func readHidden(ctx context.Context, f *os.File) ([]byte, error) {
	value, _, err := readConsolePrompt(ctx, f, nil)
	return value, err
}

func readApproval(ctx context.Context, f, output *os.File) ([]byte, bool, error) {
	return readConsolePrompt(ctx, f, output)
}

// With processed input, ConPTY can interrupt a read without delivering
// os.Interrupt to the CLI. Receive Ctrl-C as input instead, even mid-line.
func readConsolePrompt(ctx context.Context, f *os.File, echo io.Writer) ([]byte, bool, error) {
	if ctx.Err() != nil {
		return nil, false, errPromptInterrupted
	}
	handle := windows.Handle(f.Fd())
	var before uint32
	if err := windows.GetConsoleMode(handle, &before); err != nil {
		return nil, false, err
	}
	mode := before &^ (windows.ENABLE_PROCESSED_INPUT | windows.ENABLE_LINE_INPUT | windows.ENABLE_ECHO_INPUT)
	if err := windows.SetConsoleMode(handle, mode); err != nil {
		return nil, false, err
	}
	value, abandoned, err := awaitPrompt(ctx, func() ([]byte, error) {
		return readPromptLine(f, echo)
	})
	if restoreErr := windows.SetConsoleMode(handle, before); restoreErr != nil {
		clear(value)
		return nil, abandoned, errors.Join(err, restoreErr)
	}
	return value, abandoned, err
}
