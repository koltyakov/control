package main

import (
	"context"
	"errors"
	"io"
	"unicode/utf8"
)

var errPromptInterrupted = errors.New("interrupted")

// awaitPrompt runs read until it returns or ctx ends. abandoned reports that
// read may still be blocked, so the caller must exit without closing its input.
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
		if ctx.Err() != nil {
			clear(got.value)
			return nil, false, errPromptInterrupted
		}
		return got.value, false, got.err
	}
}

// readPromptLine reads unprocessed terminal input. Only the visible approval
// prompt supplies an echo writer. Read one byte at a time so a pasted second
// line stays available for the next prompt.
func readPromptLine(input io.Reader, echo io.Writer) ([]byte, error) {
	limit := 64 << 10
	if echo != nil {
		limit = 16 // Vault approval.
	}
	var answer []byte
	var key [1]byte
	overflow := false
	for {
		if _, err := io.ReadFull(input, key[:]); err != nil {
			clear(answer)
			return nil, err
		}
		switch key[0] {
		case '\x03':
			clear(answer)
			return nil, errPromptInterrupted
		case '\r':
			if echo != nil {
				_, _ = io.WriteString(echo, "\r\n")
			}
			if overflow {
				return nil, errors.New("prompt answer too long")
			}
			return answer, nil
		case '\n':
			continue
		case '\b':
			if len(answer) != 0 {
				_, size := utf8.DecodeLastRune(answer)
				clear(answer[len(answer)-size:])
				answer = answer[:len(answer)-size]
				if echo != nil {
					_, _ = io.WriteString(echo, "\b \b")
				}
			}
		default:
			if overflow || len(answer) >= limit {
				// Consume through Enter so the shell never gets the tail.
				overflow = true
				clear(answer)
				answer = nil
				continue
			}
			if echo != nil && key[0] >= ' ' && key[0] < 0x7f {
				_, _ = echo.Write(key[:])
			}
			answer = append(answer, key[0])
		}
	}
}
