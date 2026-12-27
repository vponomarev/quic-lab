package mobile

import (
	"bufio"
	"context"
	"encoding/json"
	"time"

	"quiclab/internal/gateway"
	"quiclab/internal/protocol"
)

// The echo stream is disposable. Only the transport owns application flows.
// Losing a check (including a server idle FIN) must never close those flows.
func (p *probePolicy) vpnHeartbeat(ctx context.Context, s gateway.Stream,
	open func(context.Context) (gateway.Stream, error), emit func(string, map[string]any)) {
	start := time.Now()
	last := start
	var seq uint64
	var replies <-chan protocol.Frame
	var stopReader context.CancelFunc
	startReader := func() {
		var readCtx context.Context
		readCtx, stopReader = context.WithCancel(ctx)
		replies = readVPNReplies(readCtx, s)
	}
	closeEcho := func() {
		if stopReader != nil {
			stopReader()
			stopReader = nil
		}
		if s != nil {
			s.Close()
			s = nil
		}
		replies = nil
	}
	defer closeEcho()
	timer := time.NewTimer(time.Hour)
	defer timer.Stop()
	schedule := func() (time.Duration, <-chan struct{}) {
		_, delay, changed := p.snapshot(time.Second)
		timer.Reset(delay)
		return delay, changed
	}
	interval, changed := schedule()
	if interval == sleepProbeInterval {
		closeEcho()
	} else {
		startReader()
	}
	for {
		select {
		case <-ctx.Done():
			return
		case <-changed:
			interval, changed = schedule()
			if interval == sleepProbeInterval {
				closeEcho()
			}
		case f, ok := <-replies:
			if !ok {
				closeEcho()
				continue
			}
			now := time.Now()
			fields := map[string]any{"seq": f.Seq, "rtt_ms": float64(now.Sub(start).Nanoseconds()-f.SentNS) / 1e6,
				"gap_ms": float64(now.Sub(last).Nanoseconds()) / 1e6, "connection_id": f.ConnectionID, "peer": f.Peer}
			if q, ok := s.(gateway.QStream); ok {
				fields["stream_id"] = q.StreamID()
			}
			emit("echo", fields)
			last = now
			if interval == sleepProbeInterval {
				closeEcho()
			}
		case <-timer.C:
			if ctx.Err() != nil {
				return
			}
			timer.Reset(interval)
			if s == nil {
				check, cancel := context.WithTimeout(ctx, 10*time.Second)
				next, err := gateway.Open(check, open, "echo", "")
				cancel()
				if err != nil {
					continue
				}
				s = next
				startReader()
			}
			seq++
			s.SetDeadline(time.Now().Add(45 * time.Second))
			if err := json.NewEncoder(s).Encode(protocol.Frame{Seq: seq, SentNS: time.Since(start).Nanoseconds()}); err != nil {
				closeEcho()
			}
		}
	}
}

func readVPNReplies(ctx context.Context, s gateway.Stream) <-chan protocol.Frame {
	replies := make(chan protocol.Frame)
	go func() {
		defer close(replies)
		scan := bufio.NewScanner(s)
		scan.Buffer(make([]byte, 1024), 4096)
		for scan.Scan() {
			var f protocol.Frame
			if json.Unmarshal(scan.Bytes(), &f) != nil {
				return
			}
			select {
			case replies <- f:
			case <-ctx.Done():
				return
			}
		}
	}()
	return replies
}
