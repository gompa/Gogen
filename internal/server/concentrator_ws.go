package server

import (
	"context"
	"fmt"
	"strings"
	"time"
)

// The Hub tab's WS surface (CONCENTRATOR_PLAN.md §1.2): the client sends
// "hub_op" messages for the two actions that are not a config save — "test"
// (run the TLS + auth handshake and close again, without enabling anything)
// and "disconnect" (the kill switch).
//
// Everything else the tab needs is a config field (hubEnabled / hubApiKey via
// ConfigFields) or the pushed hub status, so no other op exists.
func init() {
	wsHandlers["hub_op"] = wsHandlerEntry{handle: wsHandleConcentratorOp}
}

// concentratorTestTimeout bounds one Test connection run (dial + hello +
// close), so a black-holed endpoint cannot park the handler goroutine.
const concentratorTestTimeout = 25 * time.Second

// wsHandleConcentratorOp validates the envelope and runs the op off the read
// loop: both actions touch the network.
func wsHandleConcentratorOp(req *wsRequest) {
	s, ws, msg := req.server, req.conn, req.msg
	op := msg.HubOp
	if op == nil {
		writeNoticeError(ws, "hub", "Error: hubOp is required")
		return
	}
	switch strings.ToLower(strings.TrimSpace(op.Action)) {
	case "test":
		go s.concentratorTestOp(ws)
	case "disconnect":
		// The kill switch must not wait for a network round trip, so it runs
		// on the read loop: closing the socket is the whole action.
		s.disconnectConcentrator()
		writeNotice(ws, "hub", true, "Hub disconnected")
	default:
		writeNoticeError(ws, "hub",
			fmt.Sprintf("Error: unknown hub op %q (want test or disconnect)", op.Action))
	}
}

// concentratorTestOp runs the handshake against the built-in hub endpoint with
// the CURRENTLY STORED key and reports the outcome on the "hub" notice kind.
// It never enables the tunnel and never changes the stored settings.
func (s *Server) concentratorTestOp(ws *wsConn) {
	cfg := s.ws.GetRuntimeConfig()
	ctx, cancel := context.WithTimeout(context.Background(), concentratorTestTimeout)
	defer cancel()
	st, err := s.TestConcentrator(ctx, cfg.HubKey)
	if err != nil {
		writeNoticeError(ws, "hub", "Hub test failed: "+st.Detail)
	} else {
		writeNotice(ws, "hub", true, "Hub connected as "+st.ClientName+" at "+st.Host)
	}
	_ = ws.writeJSON(WSMessage{Type: "hub_test", HubTest: &st})
}
