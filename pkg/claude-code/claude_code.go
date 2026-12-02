package claudecode

import (
	"context"
	"errors"
)

// ErrNotImplemented is returned until the client is implemented.
var ErrNotImplemented = errors.New("claudecode: not implemented")

// Client is a skeleton client for interacting with Claude Code.
type Client struct{}

// NewClient creates a new Claude Code client.
func NewClient() *Client {
	return &Client{}
}

// Run executes a Claude Code request.
func (c *Client) Run(ctx context.Context, prompt string) (string, error) {
	return "", ErrNotImplemented
}
