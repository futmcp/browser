package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/coder/websocket"
)

// maxCDPMessage bounds one CDP reply; a Retina screenshot in base64 is several megabytes.
const maxCDPMessage = 64 << 20

// CDPCall calls one CDP method and returns its raw result. The server keeps no state between
// tool calls, so each call opens a WebSocket, makes one request and closes it. It fails with the CDP
// error text, "cdp timeout <method>", "cdp connect failed" or "cdp connection closed".
func CDPCall(wsURL, method string, params any, timeout time.Duration) (json.RawMessage, error) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	conn, _, err := websocket.Dial(ctx, wsURL, nil)
	if err != nil {
		if ctx.Err() != nil {
			return nil, fmt.Errorf("cdp timeout %s", method)
		}
		return nil, errors.New("cdp connect failed")
	}
	defer conn.CloseNow()
	conn.SetReadLimit(maxCDPMessage)
	if params == nil {
		params = map[string]any{}
	}
	req, _ := json.Marshal(map[string]any{"id": 1, "method": method, "params": params})
	if err := conn.Write(ctx, websocket.MessageText, req); err != nil {
		return nil, cdpFailure(ctx, method, err)
	}
	for {
		_, data, err := conn.Read(ctx)
		if err != nil {
			return nil, cdpFailure(ctx, method, err)
		}
		var m struct {
			ID     int             `json:"id"`
			Result json.RawMessage `json:"result"`
			Error  *struct {
				Message string `json:"message"`
			} `json:"error"`
		}
		if json.Unmarshal(data, &m) != nil || m.ID != 1 {
			continue
		}
		if m.Error != nil {
			return nil, errors.New(m.Error.Message)
		}
		if m.Result == nil {
			return json.RawMessage("{}"), nil
		}
		return m.Result, nil
	}
}

func cdpFailure(ctx context.Context, method string, _ error) error {
	if ctx.Err() != nil {
		return fmt.Errorf("cdp timeout %s", method)
	}
	return errors.New("cdp connection closed")
}
