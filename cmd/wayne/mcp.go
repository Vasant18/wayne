package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"sync"
	"time"

	"github.com/Vasant18/wayne/mcp"
)

const mcpConnectTimeout = time.Minute

// connectMCP starts every server in the config at once. If any fails, the
// others are closed and the run does not start: you asked for those tools.
func connectMCP(ctx context.Context, path string, verbose bool, stderr io.Writer) ([]*mcp.Client, error) {
	cfgs, err := mcp.LoadConfig(path)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, mcpConnectTimeout)
	defer cancel()

	var mu sync.Mutex // warnings come from several servers at once
	clients := make([]*mcp.Client, len(cfgs))
	errs := make([]error, len(cfgs))
	var wg sync.WaitGroup
	for i, cfg := range cfgs {
		cfg.Warn = func(s string) {
			mu.Lock()
			defer mu.Unlock()
			fmt.Fprintf(stderr, "  mcp %s: %s\n", cfg.Name, oneLine(s, 200))
		}
		if verbose {
			cfg.Stderr = stderr
		}
		wg.Go(func() { clients[i], errs[i] = mcp.Connect(ctx, cfg) })
	}
	wg.Wait()
	if err := errors.Join(errs...); err != nil {
		closeMCP(clients)
		return nil, err
	}
	for _, c := range clients {
		info := c.Info()
		// Name and version are the server's own claim, shown as data.
		fmt.Fprintf(stderr, "· mcp %s: %d tools · protocol %s · %s %s\n",
			c.Name(), len(c.Tools()), info.Protocol, oneLine(info.Name, 40), oneLine(info.Version, 20))
	}
	return clients, nil
}

func closeMCP(clients []*mcp.Client) {
	var wg sync.WaitGroup
	for _, c := range clients {
		if c != nil {
			wg.Go(func() { c.Close() })
		}
	}
	wg.Wait()
}
