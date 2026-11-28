package tibber

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"

	"github.com/coder/websocket"

	"github.com/langtind/ctlkit"
)

// Measurement is one reading from a live meter such as Pulse. Fields the
// meter does not report are nil.
type Measurement struct {
	Timestamp string `json:"timestamp"`
	// Power is what the home draws now, in W.
	Power float64 `json:"power"`
	// PowerProduction is what the home feeds into the grid now, in W.
	PowerProduction *float64 `json:"powerProduction"`
	// AccumulatedConsumption is the kWh used since midnight.
	AccumulatedConsumption *float64 `json:"accumulatedConsumption"`
	// CurrentL1 to CurrentL3 are the current on each phase, in A.
	CurrentL1 *float64 `json:"currentL1"`
	CurrentL2 *float64 `json:"currentL2"`
	CurrentL3 *float64 `json:"currentL3"`
	// VoltagePhase1 to VoltagePhase3 are the voltage on each phase, in V.
	VoltagePhase1 *float64 `json:"voltagePhase1"`
	VoltagePhase2 *float64 `json:"voltagePhase2"`
	VoltagePhase3 *float64 `json:"voltagePhase3"`
}

const subscriptionURLQuery = `{ viewer { websocketSubscriptionUrl } }`

const liveSubscription = `subscription($home: ID!) { liveMeasurement(homeId: $home) {
  timestamp power powerProduction accumulatedConsumption
  currentL1 currentL2 currentL3 voltagePhase1 voltagePhase2 voltagePhase3
} }`

// subprotocol is the GraphQL over websocket protocol Tibber speaks.
const subprotocol = "graphql-transport-ws"

// Live streams the readings of a home's live meter to each until ctx ends,
// each returns an error, or Tibber ends the subscription. An ended ctx is
// not an error.
func (c *Client) Live(ctx context.Context, homeID string, each func(Measurement) error) error {
	var answer struct {
		Viewer struct {
			URL string `json:"websocketSubscriptionUrl"`
		} `json:"viewer"`
	}
	if err := c.query(ctx, subscriptionURLQuery, nil, &answer); err != nil {
		return err
	}
	if answer.Viewer.URL == "" {
		return ctlkit.Errorf(ctlkit.KindUnavailable, "%s gave no address for live data", service)
	}

	// The HTTP client has a timeout for one request, which would cut the
	// stream, so the dial uses its own.
	header := http.Header{}
	header.Set("User-Agent", c.UserAgent)
	conn, resp, err := websocket.Dial(ctx, answer.Viewer.URL, &websocket.DialOptions{HTTPHeader: header, Subprotocols: []string{subprotocol}})
	if err != nil {
		if ctx.Err() != nil {
			return nil
		}
		if resp != nil && resp.StatusCode == http.StatusTooManyRequests {
			return ctlkit.Errorf(ctlkit.KindRateLimit, "%s refused the live connection: too many", service)
		}
		return ctlkit.Errorf(ctlkit.KindUnavailable, "%s: open the live connection: %v", service, err)
	}
	defer func() { _ = conn.CloseNow() }()
	conn.SetReadLimit(1 << 20)

	if err := send(ctx, conn, map[string]any{"type": "connection_init", "payload": map[string]string{"token": c.Token}}); err != nil {
		return streamError(ctx, err)
	}
	subscribed := false
	for {
		var msg struct {
			ID      string          `json:"id"`
			Type    string          `json:"type"`
			Payload json.RawMessage `json:"payload"`
		}
		_, data, err := conn.Read(ctx)
		if err != nil {
			return streamError(ctx, err)
		}
		if err := json.Unmarshal(data, &msg); err != nil {
			return fmt.Errorf("%s: read a live message: %w", service, err)
		}

		switch msg.Type {
		case "connection_ack":
			if subscribed {
				continue
			}
			subscribed = true
			sub := map[string]any{"id": "1", "type": "subscribe", "payload": map[string]any{"query": liveSubscription, "variables": map[string]string{"home": homeID}}}
			if err := send(ctx, conn, sub); err != nil {
				return streamError(ctx, err)
			}
		case "ping":
			if err := send(ctx, conn, map[string]string{"type": "pong"}); err != nil {
				return streamError(ctx, err)
			}
		case "next":
			var next struct {
				Data struct {
					LiveMeasurement *Measurement `json:"liveMeasurement"`
				} `json:"data"`
				Errors []graphQLError `json:"errors"`
			}
			if err := json.Unmarshal(msg.Payload, &next); err != nil {
				return fmt.Errorf("%s: read a live reading: %w", service, err)
			}
			if len(next.Errors) > 0 {
				return answerError(next.Errors[0])
			}
			if m := next.Data.LiveMeasurement; m != nil {
				if err := each(*m); err != nil {
					return err
				}
			}
		case "error":
			var errs []graphQLError
			if err := json.Unmarshal(msg.Payload, &errs); err != nil || len(errs) == 0 {
				return fmt.Errorf("%s refused the live subscription", service)
			}
			return answerError(errs[0])
		case "complete":
			_ = conn.Close(websocket.StatusNormalClosure, "")
			return nil
		}
	}
}

func send(ctx context.Context, conn *websocket.Conn, v any) error {
	data, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return conn.Write(ctx, websocket.MessageText, data)
}

// streamError gives a broken connection a kind. The close codes are those
// of graphql-transport-ws.
func streamError(ctx context.Context, err error) error {
	if ctx.Err() != nil {
		return nil
	}
	var closed websocket.CloseError
	if errors.As(err, &closed) {
		reason := closed.Reason
		if reason == "" {
			reason = fmt.Sprintf("code %d", closed.Code)
		}
		switch closed.Code {
		case websocket.StatusNormalClosure:
			return nil
		case 4401, 4403:
			return ctlkit.Authf("%s closed the live connection: %s", service, reason)
		case 4429:
			return ctlkit.Errorf(ctlkit.KindRateLimit, "%s closed the live connection: %s", service, reason)
		}
		return ctlkit.Errorf(ctlkit.KindUnavailable, "%s closed the live connection: %s", service, reason)
	}
	return ctlkit.Errorf(ctlkit.KindUnavailable, "%s: the live connection broke: %v", service, err)
}
