// Package cli provides the human and versioned JSON command surfaces.
package cli

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"

	"github.com/XelaJr/WhatsCLI"
	"github.com/XelaJr/WhatsCLI/internal/app"
	"github.com/XelaJr/WhatsCLI/internal/mcpserver"
	"github.com/XelaJr/WhatsCLI/internal/model"
	"github.com/XelaJr/WhatsCLI/internal/service"
	"github.com/XelaJr/WhatsCLI/internal/tui"
	"github.com/XelaJr/WhatsCLI/internal/vault"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"golang.org/x/term"
)

func Run(ctx context.Context, args []string, version string) int {
	return run(ctx, args, version, os.Stdin, os.Stdout, os.Stderr,
		term.IsTerminal(int(os.Stdin.Fd())) && term.IsTerminal(int(os.Stdout.Fd())), term.IsTerminal(int(os.Stderr.Fd())))
}

func run(ctx context.Context, args []string, version string, in io.Reader, out, stderr io.Writer, tty, prompt bool) int {
	o, err := parse(args)
	p := output{json: o.json, demo: o.demo, out: out, stderr: stderr}
	if err != nil {
		return p.fail(err)
	}
	if (o.cmd == "ui" || o.cmd == "login") && !tty {
		if len(args) == 0 {
			_ = p.emit(usage)
			return 0
		}
		return p.fail(errTTY)
	}
	switch o.cmd {
	case "status", "chats", "messages", "search", "send", "sync", "logout":
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, o.timeout)
		defer cancel()
	}
	value, err := o.execute(ctx, version, in, stderr, prompt)
	if err != nil {
		if ctx.Err() != nil && errors.Is(err, context.Canceled) && (o.cmd == "serve" || o.cmd == "ui" || o.cmd == "mcp") {
			return 0
		}
		return p.fail(err)
	}
	if value != nil {
		if err = p.emit(value); err != nil {
			return 1
		}
	}
	return 0
}

func (o options) execute(ctx context.Context, version string, in io.Reader, stderr io.Writer, prompt bool) (v any, err error) {
	var request model.SendRequest
	switch o.cmd {
	case "help":
		return usage, nil
	case "version":
		return version, nil
	case "license":
		return whatscli.Licenses(), nil
	case "forget":
		if err = app.Forget(o.dir); err != nil {
			return nil, err
		}
		return "Datos locales eliminados. Revisa los dispositivos vinculados en el móvil.", nil
	case "send":
		request, err = o.readSend(ctx, in)
		if err != nil {
			return nil, err
		}
	}
	config := app.Options{
		Dir: o.dir, Keys: o.keys(ctx, prompt), Demo: o.demo, Online: o.sync,
		Share: o.share, ShareSend: o.shareSend,
	}
	switch o.cmd {
	case "ui", "login":
		config.AllowPair = !o.offline
		config.Online = !o.offline
		config.Exclusive = o.cmd == "login"
	case "serve":
		config.Online = true
		config.Share = true
	case "mcp":
		config.Online = !o.offline
	case "send":
		config.Online = o.confirm
	case "sync", "logout":
		config.Online = true
		config.Exclusive = o.cmd == "logout"
	}
	s, err := app.Open(ctx, config)
	if err != nil {
		if errors.Is(err, vault.ErrEmpty) && o.cmd == "status" {
			return model.Status{State: "offline"}, nil
		}
		return nil, err
	}
	defer func() {
		closeErr := s.Close()
		if err == nil && closeErr != nil {
			err = closeErr
		}
	}()
	api := s.API
	if o.sync || o.cmd == "sync" || o.cmd == "send" && o.confirm {
		if err = service.WaitReady(ctx, api, true); err != nil {
			return nil, err
		}
	}
	switch o.cmd {
	case "ui", "login":
		if o.offline || s.Remote {
			st, err := api.Status(ctx)
			if err != nil {
				return nil, err
			}
			if !st.Linked {
				return nil, model.ErrUnlinked
			}
		}
		err = tui.Run(ctx, api, tui.Options{
			Version: version, LoginOnly: o.cmd == "login", ReadOnly: o.offline || s.ReadOnly, Display: s.Display,
		})
		if err != nil && model.Code(err) == "internal" {
			return nil, errTUI
		}
		if err == nil && o.cmd == "login" {
			return "Dispositivo vinculado. Abre whatscli para ver los chats.", nil
		}
		return nil, err
	case "status", "sync":
		return api.Status(ctx)
	case "chats":
		return api.Chats(ctx, model.ChatQuery{Limit: o.limit, Cursor: o.cursor, Filter: o.filter, Query: o.query})
	case "messages", "search":
		return api.Messages(ctx, model.MessageQuery{ChatID: o.chat, Limit: o.limit, Cursor: o.cursor, Query: o.query})
	case "send":
		if o.confirm && s.ReadOnly {
			return nil, errShareSend
		}
		chat, err := api.Chat(ctx, request.ChatID)
		if err != nil {
			return nil, err
		}
		if chat.ID != request.ChatID {
			return nil, model.ErrNotFound
		}
		r := sendResult{DryRun: !o.confirm, ChatID: chat.ID, Name: chat.Name, Group: chat.Group, Bytes: len(request.Text)}
		if !o.confirm {
			return r, nil
		}
		m, err := api.Send(ctx, request)
		if err != nil {
			return nil, err
		}
		r.ID, r.Status, r.Timestamp = m.ID, m.Status, m.Timestamp
		return r, nil
	case "serve":
		if o.demo {
			fmt.Fprintln(stderr, "Demo local · Datos ficticios, sin conexión con WhatsApp.")
		}
		if o.shareSend {
			fmt.Fprintln(stderr, "Sesión local compartida con escritura. Ctrl+C para terminar.")
		} else {
			fmt.Fprintln(stderr, "Sesión local de solo lectura. Ctrl+C para terminar.")
		}
		return nil, serve(ctx, api)
	case "mcp":
		if o.policy.Send && s.ReadOnly {
			return nil, errShareSend
		}
		o.policy.Offline = o.offline
		server, err := mcpserver.New(api, o.policy, version)
		if err != nil {
			return nil, err
		}
		if err = server.Run(ctx, &mcp.StdioTransport{}); err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			return nil, errMCP
		}
		return nil, nil
	case "logout":
		if err = s.Logout(ctx); err != nil {
			return nil, err
		}
		return "Dispositivo desvinculado y datos locales eliminados.", nil
	}
	return nil, errUsage
}

func (o options) readSend(ctx context.Context, in io.Reader) (model.SendRequest, error) {
	data, err := readBounded(ctx, in, model.MaxTextBytes+3)
	if ctx.Err() != nil {
		return model.SendRequest{}, ctx.Err()
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return model.SendRequest{}, err
	}
	if err != nil || len(data) > model.MaxTextBytes+2 {
		return model.SendRequest{}, errStdin
	}
	data = bytes.ReplaceAll(data, []byte("\r\n"), []byte("\n"))
	data = bytes.TrimSuffix(data, []byte("\n"))
	req := model.SendRequest{ChatID: o.to, Key: o.key, ReplyTo: o.reply, Text: string(data)}
	return req, service.ValidateSend(req)
}

func serve(ctx context.Context, api model.API) error {
	ch := api.Subscribe(ctx)
	for {
		st, err := api.Status(ctx)
		if err != nil {
			return err
		}
		if st.State == "logged_out" {
			return model.ErrUnlinked
		}
		if st.State == "error" {
			return model.ErrOffline
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case _, ok := <-ch:
			if !ok {
				return ctx.Err()
			}
		}
	}
}
