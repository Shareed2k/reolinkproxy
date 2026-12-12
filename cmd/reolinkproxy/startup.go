package main

import (
	"strings"
	"time"

	gortsplib "github.com/bluenviron/gortsplib/v5"
	"github.com/bluenviron/gortsplib/v5/pkg/base"
	"github.com/bluenviron/gortsplib/v5/pkg/description"
	"github.com/bluenviron/gortsplib/v5/pkg/headers"
)

// Keep one complete GOP, bounded independently of camera bitrate and GOP length.
// A cache that exceeds either limit is unusable until the next keyframe.
const (
	startupMaxPackets = 2048
	startupMaxBytes   = 8 * 1024 * 1024
	startupMaxAge     = 10 * time.Second
)

type startupCache struct {
	frames  []pacedFrame
	packets int
	bytes   int
	started time.Time
	updated time.Time
}

func (c *startupCache) append(frame pacedFrame, now time.Time) {
	if frame.keyframe {
		clear(c.frames)
		c.frames = c.frames[:0]
		c.packets, c.bytes = 0, 0
		c.started = now
	}
	if c.started.IsZero() {
		return
	}
	for _, pkt := range frame.pkts {
		c.packets++
		c.bytes += pkt.MarshalSize()
	}
	if c.packets > startupMaxPackets || c.bytes > startupMaxBytes || now.Sub(c.started) > startupMaxAge {
		*c = startupCache{}
		return
	}
	c.frames = append(c.frames, frame)
	c.updated = now
}

type startupReplay struct {
	stream  *rtspStreamHandler
	session *gortsplib.ServerSession
}

func (h *rtspServerHandler) prepareStartup(conn *gortsplib.ServerConn, session *gortsplib.ServerSession, stream *rtspStreamHandler) {
	if !stream.startupGOPCache {
		return
	}
	// Replay needs a real server connection and a negotiated transport;
	// multicast viewers share a socket and cannot receive private preroll.
	if conn == nil || h.server == nil {
		return
	}
	if transport := session.Transport(); transport == nil || transport.Protocol == gortsplib.ProtocolUDPMulticast {
		return
	}
	stream.publishMu.Lock()
	cache := &stream.startup
	if len(cache.frames) == 0 || time.Since(cache.updated) > time.Second || cache.packets >= h.server.WriteQueueSize {
		stream.publishMu.Unlock()
		return
	}
	h.mu.Lock()
	h.startups[conn] = &startupReplay{stream: stream, session: session}
	h.mu.Unlock()
	// Keep publication paused until OnResponse: gortsplib initializes the
	// session's RTP senders AFTER OnPlay and BEFORE OnResponse. This also keeps
	// live packets from overtaking replay when it activates the shared stream.
}

func (h *rtspServerHandler) OnResponse(conn *gortsplib.ServerConn, res *base.Response) {
	h.mu.Lock()
	replay := h.startups[conn]
	delete(h.startups, conn)
	h.mu.Unlock()
	if replay == nil {
		return
	}
	defer replay.stream.publishMu.Unlock()
	if res.StatusCode != base.StatusOK {
		return
	}

	selected := make(map[*description.Media]bool)
	for _, medi := range replay.session.Medias() {
		selected[medi] = true
	}
	var info headers.RTPInfo
	if err := info.Unmarshal(res.Header["RTP-Info"]); err != nil {
		return
	}
	first := make(map[*description.Media]bool)
	for _, frame := range replay.stream.startup.frames {
		if !selected[frame.media] {
			continue
		}
		if !first[frame.media] {
			first[frame.media] = true
			for _, entry := range info {
				if strings.HasSuffix(entry.URL, "/"+frame.media.Control) {
					seq, ts := frame.pkts[0].SequenceNumber, frame.pkts[0].Timestamp
					entry.SequenceNumber, entry.Timestamp = &seq, &ts
				}
			}
		}
		for _, pkt := range frame.pkts {
			out := *pkt
			if err := replay.session.WritePacketRTPWithNTP(frame.media, &out, frame.ntp); err != nil {
				log.Printf("RTSP startup replay: %v", err)
				replay.session.Close()
				return
			}
		}
	}
	res.Header["RTP-Info"] = info.Marshal()
}
