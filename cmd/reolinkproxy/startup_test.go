package main

import (
	"net"
	"testing"
	"time"

	gortsplib "github.com/bluenviron/gortsplib/v5"
	"github.com/bluenviron/gortsplib/v5/pkg/base"
	"github.com/bluenviron/gortsplib/v5/pkg/description"
	"github.com/bluenviron/gortsplib/v5/pkg/format"
	"github.com/bluenviron/gortsplib/v5/pkg/headers"
	"github.com/pion/rtp"
	"github.com/stretchr/testify/require"
)

func TestStartupCacheBounds(t *testing.T) {
	now := time.Now()
	frame := pacedFrame{keyframe: true, pkts: []*rtp.Packet{{Payload: []byte{0x65}}}}
	for _, name := range []string{"bytes", "packets", "age"} {
		t.Run(name, func(t *testing.T) {
			var cache startupCache
			cache.append(pacedFrame{pkts: frame.pkts}, now)
			require.Empty(t, cache.frames, "P frames alone cannot start a viewer")
			cache.append(frame, now)
			next := pacedFrame{pkts: frame.pkts}
			later := now
			switch name {
			case "bytes":
				next.pkts = []*rtp.Packet{{Payload: make([]byte, startupMaxBytes)}}
			case "packets":
				next.pkts = make([]*rtp.Packet, startupMaxPackets)
				for i := range next.pkts {
					next.pkts[i] = frame.pkts[0]
				}
			case "age":
				later = now.Add(startupMaxAge + time.Second)
			}
			cache.append(next, later)
			require.Empty(t, cache.frames)
			cache.append(pacedFrame{pkts: frame.pkts}, later)
			require.Empty(t, cache.frames, "overflow must discard the entire GOP")
			cache.append(frame, later)
			require.Len(t, cache.frames, 1, "next keyframe restores replay")
		})
	}
}

func TestStartupReplay(t *testing.T) {
	for _, proto := range []gortsplib.Protocol{gortsplib.ProtocolTCP, gortsplib.ProtocolUDP} {
		t.Run(proto.String(), func(t *testing.T) {
			listener, err := net.Listen("tcp", "127.0.0.1:0")
			require.NoError(t, err)
			h := newRTSPServerHandler()
			s := &gortsplib.Server{
				RTSPAddress: listener.Addr().String(), Handler: h,
				WriteQueueSize: 4096,
				Listen:         func(string, string) (net.Listener, error) { return listener, nil },
			}
			if proto == gortsplib.ProtocolUDP {
				s.UDPRTPAddress, s.UDPRTCPAddress = "127.0.0.1:8000", "127.0.0.1:8001"
			}
			h.server = s
			require.NoError(t, s.Start())
			defer s.Close()
			stream := newRTSPStreamHandler("cam/stream")
			stream.attachServer(s)
			stream.setStartupGOPCache(true)
			h.addStream("cam/stream", stream)
			video := &description.Media{
				Type: description.MediaTypeVideo, Control: "trackID=0",
				Formats: []format.Format{&format.H264{
					PayloadTyp: 96, PacketizationMode: 1,
					SPS: []byte{0x67, 0x64, 0, 0x33, 0xac, 0x15, 0x14, 0xa0, 0xa0, 0x2f, 0xf9, 0x50}, PPS: []byte{0x68, 0xee, 0x3c, 0xb0},
				}},
			}
			audio := &description.Media{
				Type: description.MediaTypeAudio, Control: "trackID=1",
				Formats: []format.Format{&format.G711{PayloadTyp: 0, SampleRate: 8000, ChannelCount: 1}},
			}
			require.NoError(t, stream.setReady(video, audio))
			defer stream.stream.Close()
			emit := func(seq uint16, key bool) {
				nal := byte(0x41)
				if key {
					nal = 0x65
				}
				stream.writeFrame(pacedFrame{media: video, keyframe: key, ntp: time.Now(), pkts: []*rtp.Packet{{
					Header: rtp.Header{Version: 2, PayloadType: 96, Marker: true, SequenceNumber: seq, Timestamp: uint32(seq) * 9000}, Payload: []byte{nal, 0x80},
				}}})
			}
			emit(100, true)
			stream.writeFrame(pacedFrame{media: audio, ntp: time.Now(), pkts: []*rtp.Packet{{Header: rtp.Header{Version: 2, PayloadType: 0}, Payload: []byte{0xff}}}})
			emit(101, false)
			connect := func() (*gortsplib.Client, chan uint16) {
				c := &gortsplib.Client{Scheme: "rtsp", Host: listener.Addr().String(), Protocol: &proto}
				require.NoError(t, c.Start())
				t.Cleanup(c.Close)
				u, err := base.ParseURL("rtsp://" + listener.Addr().String() + "/cam/stream")
				require.NoError(t, err)
				desc, _, err := c.Describe(u)
				require.NoError(t, err)
				// A viewer requesting only video must not receive the cached audio.
				require.NoError(t, c.SetupAll(desc.BaseURL, desc.Medias[:1]))
				packets := make(chan uint16, 32)
				c.OnPacketRTPAny(func(_ *description.Media, _ format.Format, p *rtp.Packet) { packets <- p.SequenceNumber })
				res, err := c.Play(nil)
				require.NoError(t, err)
				var info headers.RTPInfo
				require.NoError(t, info.Unmarshal(res.Header["RTP-Info"]))
				require.Equal(t, uint16(100), *info[0].SequenceNumber)
				require.Equal(t, uint32(900000), *info[0].Timestamp)
				return c, packets
			}
			expect := func(ch chan uint16, seqs ...uint16) {
				for _, seq := range seqs {
					select {
					case got := <-ch:
						require.Equal(t, seq, got)
					case <-time.After(time.Second):
						t.Fatalf("waiting for RTP sequence %d", seq)
					}
				}
			}
			c1, p1 := connect()
			expect(p1, 100, 101)
			emit(102, false)
			expect(p1, 102)
			_, p2 := connect()
			expect(p2, 100, 101, 102)
			emit(103, false)
			expect(p1, 103)
			expect(p2, 103)
			_, err = c1.Pause()
			require.NoError(t, err)
			emit(104, true)
			expect(p2, 104)
			_, err = c1.Play(nil)
			require.NoError(t, err)
			expect(p1, 104)
			emit(105, false)
			expect(p1, 105)
			expect(p2, 105)
		})
	}
}

func TestStartupCacheDisabledAndCleared(t *testing.T) {
	stream := newRTSPStreamHandler("cam/stream")
	frame := pacedFrame{keyframe: true, pkts: []*rtp.Packet{{Header: rtp.Header{Version: 2}, Payload: []byte{0x65}}}}
	stream.writeFrame(frame)
	require.Empty(t, stream.startup.frames)

	stream.setStartupGOPCache(true)
	stream.writeFrame(frame)
	require.Len(t, stream.startup.frames, 1)

	stream.clearStartupCache()
	require.Empty(t, stream.startup.frames)
}
