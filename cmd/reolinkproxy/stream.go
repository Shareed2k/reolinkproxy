package main

import (
	"fmt"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	gortsplib "github.com/bluenviron/gortsplib/v5"
	"github.com/bluenviron/gortsplib/v5/pkg/base"
	"github.com/bluenviron/gortsplib/v5/pkg/description"
	"github.com/bluenviron/gortsplib/v5/pkg/format"
	"github.com/bluenviron/gortsplib/v5/pkg/format/rtplpcm"
	"github.com/bluenviron/gortsplib/v5/pkg/format/rtpmpeg4audio"
	"github.com/bluenviron/mediacommon/v2/pkg/codecs/mpeg4audio"
	"github.com/shareed2k/reolinkproxy/pkg/codec"
	"github.com/shareed2k/reolinkproxy/pkg/media"
)

type rtspServerHandler struct {
	mu       sync.RWMutex
	streams  map[string]*rtspStreamHandler
	talks    map[string]*rtspTalkPublisher
	talkSDP  map[string]*rtspTalkPublisher
	server   *gortsplib.Server
	startups map[*gortsplib.ServerConn]*startupReplay
}

func newRTSPServerHandler() *rtspServerHandler {
	return &rtspServerHandler{
		streams:  make(map[string]*rtspStreamHandler),
		talks:    make(map[string]*rtspTalkPublisher),
		talkSDP:  make(map[string]*rtspTalkPublisher),
		startups: make(map[*gortsplib.ServerConn]*startupReplay),
	}
}

func (h *rtspServerHandler) addStream(path string, stream *rtspStreamHandler) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.streams[strings.TrimPrefix(path, "/")] = stream
}

func (h *rtspServerHandler) getStream(path string) *rtspStreamHandler {
	h.mu.RLock()
	defer h.mu.RUnlock()
	for p, s := range h.streams {
		if samePath(path, p) {
			return s
		}
	}
	return nil
}

func (h *rtspServerHandler) addTalk(path string, talk *rtspTalkPublisher) {
	h.mu.Lock()
	defer h.mu.Unlock()
	path = strings.TrimPrefix(path, "/")
	h.talks[path] = talk
	h.talkSDP[path] = talk
}

func (h *rtspServerHandler) addTalkAlias(path string, talk *rtspTalkPublisher) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.talks[strings.TrimPrefix(path, "/")] = talk
}

func (h *rtspServerHandler) getTalk(path string) *rtspTalkPublisher {
	h.mu.RLock()
	defer h.mu.RUnlock()
	for p, talk := range h.talks {
		if samePath(path, p) {
			return talk
		}
	}
	return nil
}

func (h *rtspServerHandler) getTalkSDP(path string) *rtspTalkPublisher {
	h.mu.RLock()
	defer h.mu.RUnlock()
	for p, talk := range h.talkSDP {
		if samePath(path, p) {
			return talk
		}
	}
	return nil
}

func shouldUseTalkSetup(session *gortsplib.ServerSession) bool {
	if session == nil {
		return false
	}
	if session.AnnouncedDescription() != nil {
		return true
	}

	switch session.State() {
	case gortsplib.ServerSessionStatePreRecord, gortsplib.ServerSessionStateRecord:
		return true
	default:
		return false
	}
}

func sessionHasBackChannel(session *gortsplib.ServerSession) bool {
	if session == nil {
		return false
	}

	for _, media := range session.Medias() {
		if media != nil && media.Type == description.MediaTypeAudio && media.IsBackChannel {
			return true
		}
	}

	return false
}

// streamReadyTimeout bounds how long DESCRIBE/SETUP wait for the camera's
// parameter sets before answering 503.
const streamReadyTimeout = 10 * time.Second

// notReadyResponse is the 503 answer for a stream that has not produced its
// parameter sets yet; Retry-After tells clients when to try again.
func notReadyResponse() *base.Response {
	return &base.Response{
		StatusCode: base.StatusServiceUnavailable,
		Header:     base.Header{"Retry-After": base.HeaderValue{"2"}},
	}
}

func (h *rtspServerHandler) OnDescribe(ctx *gortsplib.ServerHandlerOnDescribeCtx) (*base.Response, *gortsplib.ServerStream, error) {
	stream := h.getStream(ctx.Path)
	if stream != nil {
		// Wait up to 10 seconds for the stream to become ready (VPS/SPS/PPS
		// extracted). The backchannel itself is negotiated by gortsplib from
		// the client's own Require header; per RFC 2326 §12.32 Require is a
		// request header, so the server does not echo it.
		if readyStream := stream.waitReady(streamReadyTimeout); readyStream != nil {
			return &base.Response{StatusCode: base.StatusOK}, readyStream, nil
		}

		log.Printf("RTSP Client DESCRIBE: path=%s (503 Service Unavailable - not ready)", ctx.Path)
		return notReadyResponse(), nil, fmt.Errorf("stream not ready yet")
	}

	if talk := h.getTalkSDP(ctx.Path); talk != nil {
		desc, err := talk.describe(h.server)
		if err != nil {
			log.Printf("RTSP Client DESCRIBE: path=%s (400 Bad Request - talk error: %v)", ctx.Path, err)
			return &base.Response{StatusCode: base.StatusBadRequest}, nil, err
		}
		log.Printf("RTSP Client DESCRIBE: path=%s (200 OK - talk)", ctx.Path)
		return &base.Response{StatusCode: base.StatusOK}, desc, nil
	}

	log.Printf("RTSP Client DESCRIBE: path=%s (404 Not Found)", ctx.Path)
	return &base.Response{StatusCode: base.StatusNotFound}, nil, nil
}

func (h *rtspServerHandler) OnSetup(ctx *gortsplib.ServerHandlerOnSetupCtx) (*base.Response, *gortsplib.ServerStream, error) {
	if shouldUseTalkSetup(ctx.Session) {
		if h.getTalk(ctx.Path) != nil {
			// Publishers carry their own SDP via ANNOUNCE; gortsplib requires a
			// nil stream from OnSetup for sessions in pre-record state.
			log.Printf("RTSP Client SETUP: path=%s (200 OK - talk)", ctx.Path)
			return &base.Response{StatusCode: base.StatusOK}, nil, nil
		}
	}

	stream := h.getStream(ctx.Path)
	if stream != nil {
		attachSessionToStream(ctx.Session, stream)

		// Wait up to 10 seconds for the stream to become ready (VPS/SPS/PPS extracted)
		if readyStream := stream.waitReady(streamReadyTimeout); readyStream != nil {
			return &base.Response{StatusCode: base.StatusOK}, readyStream, nil
		}

		// Fallback: If the stream isn't ready but it's a talk-capable path,
		// we should still allow it to fall through to the talk handler
		// instead of returning 503, because backchannels don't need the video stream to be ready.
		if h.getTalk(ctx.Path) == nil {
			log.Printf("RTSP Client SETUP: path=%s (503 Service Unavailable - not ready)", ctx.Path)
			return notReadyResponse(), nil, fmt.Errorf("stream not ready yet")
		}
	}

	if talk := h.getTalk(ctx.Path); talk != nil {
		desc, err := talk.describe(h.server)
		if err != nil {
			log.Printf("RTSP Client SETUP: path=%s (400 Bad Request - talk error: %v)", ctx.Path, err)
			return &base.Response{StatusCode: base.StatusBadRequest}, nil, err
		}
		log.Printf("RTSP Client SETUP: path=%s (200 OK - talk fallback)", ctx.Path)
		return &base.Response{StatusCode: base.StatusOK}, desc, nil
	}

	log.Printf("RTSP Client SETUP: path=%s (404 Not Found)", ctx.Path)
	return &base.Response{StatusCode: base.StatusNotFound}, nil, fmt.Errorf("rtsp setup: stream not found for path %q", ctx.Path)
}

func (h *rtspServerHandler) OnPlay(ctx *gortsplib.ServerHandlerOnPlayCtx) (*base.Response, error) {
	stream := h.getStream(ctx.Path)
	if stream == nil && h.getTalk(ctx.Path) != nil {
		// RFC 2326: PLAY on a record-only (talk) resource is a state error.
		return &base.Response{StatusCode: base.StatusMethodNotValidInThisState}, fmt.Errorf("rtsp play: talk path %q does not support PLAY", ctx.Path)
	}

	if stream == nil {
		return &base.Response{StatusCode: base.StatusNotFound}, fmt.Errorf("rtsp play: stream not found for path %q", ctx.Path)
	}

	state := attachSessionToStream(ctx.Session, stream)
	if state == nil || state.stream == nil {
		return &base.Response{StatusCode: base.StatusNotFound}, fmt.Errorf("rtsp play: no stream state for path %q", ctx.Path)
	}

	starting := !state.playing
	if !state.playing {
		log.Printf("RTSP Client PLAY: path=%s", ctx.Path)
		state.stream.addClient(ctx.Session)
		state.playing = true
	}

	if talk := h.getTalk(ctx.Path); talk != nil && sessionHasBackChannel(ctx.Session) {
		if err := talk.startBackChannel(ctx.Session, ctx.Path); err != nil {
			log.Printf("talk %s backchannel unavailable for path %s: %v", talk.cameraName, ctx.Path, err)
		}
	}

	if starting {
		h.prepareStartup(ctx.Conn, ctx.Session, stream)
	}

	return &base.Response{StatusCode: base.StatusOK}, nil
}

func (h *rtspServerHandler) OnPause(ctx *gortsplib.ServerHandlerOnPauseCtx) (*base.Response, error) {
	state, ok := ctx.Session.UserData().(*rtspSessionState)
	hadTalk := ok && state != nil && state.talk != nil
	if ok && state != nil && state.talk != nil {
		state.talk.close()
		state.talk = nil
	}
	if hadTalk && (state == nil || state.stream == nil) {
		return &base.Response{StatusCode: base.StatusOK}, nil
	}

	if !ok || state == nil || state.stream == nil {
		// RFC 2326 §11.3.6: PAUSE outside a valid playing state is 455.
		return &base.Response{StatusCode: base.StatusMethodNotValidInThisState}, fmt.Errorf("rtsp pause: session has no associated stream")
	}

	if state.playing {
		state.stream.removeClient(ctx.Session)
		state.playing = false
	}
	return &base.Response{StatusCode: base.StatusOK}, nil
}

func (h *rtspServerHandler) OnSessionClose(ctx *gortsplib.ServerHandlerOnSessionCloseCtx) {
	log.Printf("RTSP Client CLOSE: err=%v", ctx.Error)
	if state, ok := ctx.Session.UserData().(*rtspSessionState); ok && state != nil {
		if state.stream != nil && state.playing {
			state.stream.removeClient(ctx.Session)
			state.playing = false
		}
		if state.talk != nil {
			if state.talk.publisher != nil {
				log.Printf("talk %s rtsp session closed: %v", state.talk.publisher.cameraName, ctx.Error)
				state.talk.publisher.finish(state.talk)
			}
			state.talk.close()
			state.talk = nil
		}
	}
}

//nolint:unparam
func (h *rtspServerHandler) OnGetParameter(_ *gortsplib.ServerHandlerOnGetParameterCtx) (*base.Response, error) {
	return &base.Response{StatusCode: base.StatusOK}, nil
}

type rtspStreamHandler struct {
	server *gortsplib.Server
	path   string

	mu      sync.RWMutex
	stream  *gortsplib.ServerStream
	readyCh chan struct{} // closed by setReady; nil afterwards
	clients map[*gortsplib.ServerSession]struct{}
	extras  []*description.Media
	mirrors []*rtspStreamHandler

	publishMu       sync.Mutex
	startup         startupCache
	startupGOPCache bool
}

func newRTSPStreamHandler(path string) *rtspStreamHandler {
	return &rtspStreamHandler{
		path:    strings.TrimPrefix(path, "/"),
		readyCh: make(chan struct{}),
		clients: make(map[*gortsplib.ServerSession]struct{}),
	}
}

func (h *rtspStreamHandler) setStartupGOPCache(enabled bool) {
	h.startupGOPCache = enabled
}

// clearStartupCache discards cached media when the stream pauses, so a stale
// GOP is never replayed after the next resume.
func (h *rtspStreamHandler) clearStartupCache() {
	h.publishMu.Lock()
	h.startup = startupCache{}
	h.mu.RLock()
	mirrors := h.mirrors
	h.mu.RUnlock()
	h.publishMu.Unlock()
	for _, mirror := range mirrors {
		mirror.clearStartupCache()
	}
}

// waitReady blocks until the stream is initialized or the timeout elapses,
// replacing the previous 100ms sleep-poll inside DESCRIBE/SETUP handlers.
func (h *rtspStreamHandler) waitReady(timeout time.Duration) *gortsplib.ServerStream {
	h.mu.RLock()
	stream := h.stream
	ch := h.readyCh
	h.mu.RUnlock()
	if stream != nil {
		return stream
	}
	if ch == nil {
		return nil
	}

	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-ch:
		h.mu.RLock()
		stream = h.stream
		h.mu.RUnlock()
		return stream
	case <-timer.C:
		return nil
	}
}

func (h *rtspStreamHandler) attachServer(server *gortsplib.Server) {
	h.server = server
}

func (h *rtspStreamHandler) setExtraMedias(medias ...*description.Media) {
	h.mu.Lock()
	defer h.mu.Unlock()

	filtered := make([]*description.Media, 0, len(medias))
	for _, media := range medias {
		if media != nil {
			filtered = append(filtered, media)
		}
	}
	h.extras = filtered
}

func (h *rtspStreamHandler) addMirror(mirror *rtspStreamHandler) {
	if mirror == nil {
		return
	}

	h.mu.Lock()
	defer h.mu.Unlock()
	h.mirrors = append(h.mirrors, mirror)
}

func (h *rtspStreamHandler) ready() bool {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return h.stream != nil
}

func (h *rtspStreamHandler) addClient(session *gortsplib.ServerSession) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.clients[session] = struct{}{}
}

func (h *rtspStreamHandler) removeClient(session *gortsplib.ServerSession) {
	h.mu.Lock()
	defer h.mu.Unlock()
	delete(h.clients, session)
}

func (h *rtspStreamHandler) hasClients() bool {
	h.mu.RLock()
	clients := len(h.clients)
	mirrors := append([]*rtspStreamHandler(nil), h.mirrors...)
	h.mu.RUnlock()

	if clients > 0 {
		return true
	}
	for _, mirror := range mirrors {
		if mirror.hasClients() {
			return true
		}
	}
	return false
}

func (h *rtspStreamHandler) setReady(medias ...*description.Media) error {
	h.mu.Lock()
	if h.server == nil {
		h.mu.Unlock()
		return fmt.Errorf("rtsp server is not attached")
	}

	if h.stream == nil {
		filtered := make([]*description.Media, 0, len(medias))
		for _, media := range medias {
			if media != nil {
				filtered = append(filtered, media)
			}
		}
		filtered = append(filtered, h.extras...)
		if len(filtered) == 0 {
			h.mu.Unlock()
			return fmt.Errorf("rtsp session requires at least one media")
		}

		desc := &description.Session{Medias: filtered}
		stream := &gortsplib.ServerStream{Desc: desc, Server: h.server}
		if err := stream.Initialize(); err != nil {
			h.mu.Unlock()
			return fmt.Errorf("initialize stream: %w", err)
		}
		h.stream = stream
		if h.readyCh != nil {
			close(h.readyCh)
			h.readyCh = nil
		}
	}
	mirrors := append([]*rtspStreamHandler(nil), h.mirrors...)
	h.mu.Unlock()

	for _, mirror := range mirrors {
		if err := mirror.setReady(medias...); err != nil {
			return fmt.Errorf("prepare rtsp mirror %s: %w", mirror.path, err)
		}
	}

	return nil
}

// writeFrame keeps access units atomic with respect to a new viewer's replay.
func (h *rtspStreamHandler) writeFrame(frame pacedFrame) {
	h.publishMu.Lock()
	if h.startupGOPCache {
		h.startup.append(frame, time.Now())
	}
	h.mu.RLock()
	stream := h.stream
	mirrors := h.mirrors
	h.mu.RUnlock()
	if stream != nil {
		for _, pkt := range frame.pkts {
			// gortsplib rewrites SSRC. Keep the cached packet immutable.
			out := *pkt
			if frame.ntp.IsZero() {
				_ = stream.WritePacketRTP(frame.media, &out)
			} else {
				_ = stream.WritePacketRTPWithNTP(frame.media, &out, frame.ntp)
			}
		}
	}
	h.publishMu.Unlock()
	for _, mirror := range mirrors {
		mirror.writeFrame(frame)
	}
}

type audioPublisher struct {
	media          *description.Media
	aacEncoder     *rtpmpeg4audio.Encoder
	g711Encoder    *rtplpcm.Encoder
	adpcmDecoder   *codec.ADPCMDecoder
	audioPacer     *mediaPacer
	nextTimestamp  uint32
	timestampGuard rtpTimestampGuard
	unsupported    bool
	lateIgnored    bool
	aligned        bool
	driftSinceUS   uint64
	startupUntil   time.Time

	// NTP anchor for RTCP Sender Reports: most camera audio packets carry no
	// timestamp, so their NTP is extrapolated from the last authoritative
	// packet via the RTP timestamp distance.
	ntpAnchor              time.Time
	ntpAnchorRTP           uint32
	ntpAnchorAuthoritative bool
}

// ntpForBase returns the wall-clock time of the frame starting at
// baseTimestamp, anchoring on authoritative camera timestamps and
// extrapolating between them so every frame carries an honest SR mapping.
// Cameras whose audio packets carry no timestamps at all (common) anchor to
// the arrival wall clock instead — capture time, not emission time — with a
// drift guard that re-anchors when the camera clock diverges.
func (p *audioPublisher) ntpForBase(timestamp mediaTimestamp, baseTimestamp uint32, sampleRate int, frameDuration time.Duration) time.Time {
	if sampleRate <= 0 {
		return time.Time{}
	}
	if ntp := ntpFromMicros(timestamp.Microseconds); timestamp.Authoritative && !ntp.IsZero() {
		p.ntpAnchor = ntp
		p.ntpAnchorRTP = baseTimestamp
		p.ntpAnchorAuthoritative = true
		return ntp
	}
	// An arrival-based anchor lands after the frame was fully captured, while
	// baseTimestamp marks its start — shift back by the frame duration.
	if p.ntpAnchor.IsZero() {
		p.ntpAnchor = time.Now().Add(-frameDuration)
		p.ntpAnchorRTP = baseTimestamp
		p.ntpAnchorAuthoritative = false
		return p.ntpAnchor
	}

	delta := int32(baseTimestamp - p.ntpAnchorRTP) // signed to survive RTP wrap
	extrapolated := p.ntpAnchor.Add(time.Duration(delta) * time.Second / time.Duration(sampleRate))
	if !p.ntpAnchorAuthoritative {
		if drift := time.Since(extrapolated.Add(frameDuration)); drift > time.Second || drift < -time.Second {
			p.ntpAnchor = time.Now().Add(-frameDuration)
			p.ntpAnchorRTP = baseTimestamp
			return p.ntpAnchor
		}
	}
	return extrapolated
}

type mediaTimestamp struct {
	Microseconds  uint64
	Valid         bool
	Authoritative bool
}

func (p *audioPublisher) ready() bool {
	return p.media != nil && (p.aacEncoder != nil || p.g711Encoder != nil)
}

func (p *audioPublisher) mediaDescription() *description.Media {
	return p.media
}

// awaitingStartupDecision holds back the RTSP path for up to 2s after the
// first exposable video frame (now) so audio can join the SDP. The window
// opens here, not at the first packet: some cameras (E1) send info packets
// seconds before their first keyframe and their audio only with it.
func (p *audioPublisher) awaitingStartupDecision(now time.Time) bool {
	if p.ready() || p.unsupported {
		return false
	}
	if p.startupUntil.IsZero() {
		p.startupUntil = now.Add(2 * time.Second)
	}
	return now.Before(p.startupUntil)
}

func (p *audioPublisher) markUnsupported(reason string) {
	if p.unsupported {
		return
	}
	p.unsupported = true
	log.Printf("audio passthrough disabled: %s", reason)
}

func (p *audioPublisher) processAAC(data []byte, timestamp mediaTimestamp, handler *rtspStreamHandler, meta *streamMetadata, publish bool) error {
	aus, cfg, err := media.ParseAACAccessUnits(data)
	if err != nil {
		p.markUnsupported(fmt.Sprintf("invalid AAC/ADTS payload: %v", err))
		return nil
	}

	if !p.ready() {
		if handler.ready() {
			if !p.lateIgnored {
				p.lateIgnored = true
				log.Printf("audio arrived after RTSP session creation; keeping stream video-only")
			}
			return nil
		}

		audioFormat := &format.MPEG4Audio{
			PayloadTyp:       97,
			Config:           cfg,
			SizeLength:       13,
			IndexLength:      3,
			IndexDeltaLength: 3,
		}
		encoder, err := audioFormat.CreateEncoder()
		if err != nil {
			return fmt.Errorf("create AAC RTP encoder: %w", err)
		}

		p.media = &description.Media{
			Type:    description.MediaTypeAudio,
			Control: "trackID=1",
			Formats: []format.Format{audioFormat},
		}
		p.aacEncoder = encoder
		meta.setAudioAAC(cfg.SampleRate, int(cfg.ChannelConfig))

		log.Printf("audio configured codec=AAC sample_rate=%d channels=%d", cfg.SampleRate, cfg.ChannelConfig)
	}

	if !handler.ready() {
		return nil
	}
	if !publish {
		p.aligned = false
		return nil
	}

	duration := uint32(len(aus)) * mpeg4audio.SamplesPerAccessUnit //#nosec G115
	baseTimestamp, ok := p.frameTimestamp(timestamp, cfg.SampleRate, duration)
	if !ok {
		return nil
	}
	pkts, err := p.aacEncoder.Encode(aus)
	if err != nil {
		return fmt.Errorf("encode AAC RTP: %w", err)
	}
	baseTimestamp = p.timestampGuard.applyBaseToPackets(pkts, baseTimestamp, duration)
	for _, pkt := range pkts {
		pkt.Timestamp += baseTimestamp
	}
	samples := len(aus) * mpeg4audio.SamplesPerAccessUnit
	paceDur := time.Microsecond * time.Duration(int64(samples)*1_000_000/int64(cfg.SampleRate))
	p.audioPacer.enqueue(pacedFrame{pkts: pkts, media: p.media, duration: paceDur, ntp: p.ntpForBase(timestamp, baseTimestamp, cfg.SampleRate, paceDur)})

	p.nextTimestamp = baseTimestamp + duration
	return nil
}

func (p *audioPublisher) processADPCM(data []byte, timestamp mediaTimestamp, handler *rtspStreamHandler, meta *streamMetadata, publish bool) error {
	if p.adpcmDecoder == nil {
		p.adpcmDecoder = &codec.ADPCMDecoder{}
	}

	pcm := p.adpcmDecoder.Decode(data)
	pcma := codec.EncodePCMA(pcm)

	sampleRate := 8000 // Reolink usually sends ADPCM at 8kHz
	channelCount := 1

	if !p.ready() {
		if handler.ready() {
			if !p.lateIgnored {
				p.lateIgnored = true
				log.Printf("audio arrived after RTSP session creation; keeping stream video-only")
			}
			return nil
		}

		audioFormat := &format.G711{
			PayloadTyp:   8, // PCMA
			MULaw:        false,
			SampleRate:   sampleRate,
			ChannelCount: channelCount,
		}
		encoder, err := audioFormat.CreateEncoder()
		if err != nil {
			return fmt.Errorf("create G711 RTP encoder: %w", err)
		}

		p.media = &description.Media{
			Type:    description.MediaTypeAudio,
			Control: "trackID=1",
			Formats: []format.Format{audioFormat},
		}
		p.g711Encoder = encoder
		meta.setAudioG711(sampleRate, channelCount)

		log.Printf("audio configured codec=PCMA sample_rate=%d channels=%d", sampleRate, channelCount)
	}

	if !handler.ready() {
		return nil
	}
	if !publish {
		p.aligned = false
		return nil
	}

	duration := uint32(len(pcm)) //#nosec G115
	baseTimestamp, ok := p.frameTimestamp(timestamp, sampleRate, duration)
	if !ok {
		return nil
	}
	pkts, err := p.g711Encoder.Encode(pcma)
	if err != nil {
		return fmt.Errorf("encode G711 RTP: %w", err)
	}
	baseTimestamp = p.timestampGuard.applyBaseToPackets(pkts, baseTimestamp, duration)
	for _, pkt := range pkts {
		pkt.Timestamp += baseTimestamp
	}
	paceDur := time.Microsecond * time.Duration(int64(len(pcm))*1_000_000/int64(sampleRate))
	p.audioPacer.enqueue(pacedFrame{pkts: pkts, media: p.media, duration: paceDur, ntp: p.ntpForBase(timestamp, baseTimestamp, sampleRate, paceDur)})

	p.nextTimestamp = baseTimestamp + duration
	return nil
}

type streamMetadata struct {
	mu sync.RWMutex

	cameraName      string
	name            string
	token           string
	path            string
	width           uint32
	height          uint32
	fps             uint8
	audioCodec      string
	audioSampleRate int
	audioChannels   int
	videoCodec      string

	// health tracking for the ONVIF /healthz endpoint (issue #24)
	rtspHandler      *rtspStreamHandler
	startedAtMicro   atomic.Int64
	lastVideoAtMicro atomic.Int64

	// camera control access for the ONVIF PTZ service (issue #23)
	device               *CameraDevice
	channel              uint8
	ptzRelativeMsPerUnit int

	// snapMu serializes Baichuan snapshot captures per stream
	snapMu sync.Mutex
}

// videoAge reports how long ago the stream delivered a video packet, falling
// back to stream-loop start when none arrived yet. ok is false until the
// stream loop has started.
func (m *streamMetadata) videoAge(now time.Time) (time.Duration, bool) {
	last := m.lastVideoAtMicro.Load()
	if last == 0 {
		last = m.startedAtMicro.Load()
	}
	if last == 0 {
		return 0, false
	}
	return now.Sub(time.UnixMicro(last)), true
}

type streamMetadataSnapshot struct {
	Name            string
	Token           string
	Path            string
	Width           uint32
	Height          uint32
	FPS             uint8
	AudioCodec      string
	AudioSampleRate int
	AudioChannels   int
	VideoCodec      string
}

func (m *streamMetadata) setVideoInfo(width uint32, height uint32, fps uint8, codec string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.width = width
	m.height = height
	m.fps = fps
	if codec != "" {
		m.videoCodec = codec
	}
}

func (m *streamMetadata) setVideoCodec(codec string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.videoCodec = codec
}

func (m *streamMetadata) setAudioAAC(sampleRate int, channels int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.audioCodec = "AAC"
	m.audioSampleRate = sampleRate
	m.audioChannels = channels
}

func (m *streamMetadata) setAudioG711(sampleRate int, channels int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.audioCodec = "PCMA"
	m.audioSampleRate = sampleRate
	m.audioChannels = channels
}

func (m *streamMetadata) snapshot() streamMetadataSnapshot {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return streamMetadataSnapshot{
		Name:            m.name,
		Token:           m.token,
		Path:            m.path,
		Width:           m.width,
		Height:          m.height,
		FPS:             m.fps,
		AudioCodec:      m.audioCodec,
		AudioSampleRate: m.audioSampleRate,
		AudioChannels:   m.audioChannels,
		VideoCodec:      m.videoCodec,
	}
}

func (s streamMetadataSnapshot) normalized() streamMetadataSnapshot {
	if s.Width == 0 {
		s.Width = 3840
	}
	if s.Height == 0 {
		s.Height = 2160
	}
	if s.FPS == 0 {
		s.FPS = 15
	}
	if s.VideoCodec == "" {
		if strings.Contains(strings.ToLower(s.Name), "sub") || strings.Contains(strings.ToLower(s.Name), "extern") {
			s.VideoCodec = "H264"
		} else {
			s.VideoCodec = "H265" // default fallback for main
		}
	}
	return s
}

func getOutboundIP() string {
	conn, err := net.Dial("udp", "8.8.8.8:80")
	if err != nil {
		return ""
	}
	defer conn.Close()
	localAddr := conn.LocalAddr().(*net.UDPAddr)
	return localAddr.IP.String()
}

func advertisedAuthority(address string, overrideHost string) string {
	host := ""
	port := ""

	if parsedHost, parsedPort, err := net.SplitHostPort(address); err == nil {
		host = parsedHost
		port = parsedPort
	} else if strings.HasPrefix(address, ":") {
		port = strings.TrimPrefix(address, ":")
	} else {
		host = address
	}

	if overrideHost != "" {
		host = overrideHost
	}
	if host == "" || host == "0.0.0.0" || host == "::" {
		if outbound := getOutboundIP(); outbound != "" {
			host = outbound
		} else {
			host = "127.0.0.1"
		}
	}
	if port == "" {
		return host
	}
	return net.JoinHostPort(host, port)
}

func buildURL(scheme string, authority string, path string) string {
	path = "/" + strings.TrimPrefix(path, "/")
	return fmt.Sprintf("%s://%s%s", scheme, authority, path)
}

func samePath(got string, want string) bool {
	got = strings.Trim(strings.TrimSpace(got), "/")
	want = strings.Trim(strings.TrimSpace(want), "/")
	return got == want
}

func coalesce(next []byte, fallback []byte) []byte {
	// A valid H264/H265 parameter set (SPS, PPS, VPS) is at least 4 bytes long.
	// Reolink cameras often send truncated or empty NALUs (e.g. length 1)
	// over UDP/TCP streams due to network jitter or bugs.
	// If we cache a truncated SPS, FFmpeg fails to determine the stream's
	// width/height, causing "unspecified size" errors.
	if len(next) >= 4 {
		return next
	}
	return fallback
}

func rtpTimestampForClock(microseconds uint64, clockRate int) uint32 {
	seconds := microseconds / 1_000_000
	rem := microseconds % 1_000_000
	return uint32(seconds*uint64(clockRate) + (rem*uint64(clockRate))/1_000_000) //#nosec G115
}

func rtpTimestampForMediaTime(timestamp mediaTimestamp, clockRate int) (uint32, bool) {
	if !timestamp.Valid {
		return 0, false
	}
	return rtpTimestampForClock(timestamp.Microseconds, clockRate), true
}

// Timestamp-less audio may drift audioDriftLimit off the video clock before
// its RTP timeline is realigned, and the drift must persist for
// audioDriftHold first, so a delivery stall is not mistaken for lost audio.
const (
	audioDriftLimit = 150 * time.Millisecond
	audioDriftHold  = time.Second
)

// videoClock follows the RTP timestamps actually sent for video as an
// unwrapped microsecond clock, extrapolated by wall time since the last
// frame: the timeline RTP-synced clients line audio up against.
type videoClock struct {
	baseUS int64
	ticks  int64
	last   uint32
	rate   int64
	at     time.Time
}

func (c *videoClock) update(ts uint32, rate int, at time.Time) {
	if c.rate == 0 {
		c.baseUS = at.UnixMicro()
	} else {
		c.ticks += int64(int32(ts - c.last)) //#nosec G115
	}
	c.last, c.rate, c.at = ts, int64(rate), at
}

func (c *videoClock) timestamp(now time.Time) mediaTimestamp {
	if c.rate == 0 {
		return mediaTimestamp{}
	}
	return mediaTimestamp{Microseconds: uint64(c.baseUS + c.ticks*1_000_000/c.rate + now.Sub(c.at).Microseconds()), Valid: true} //#nosec G115
}

// frameTimestamp returns the RTP timestamp of the next audio frame, or false
// to drop it. Authoritative camera timestamps are used as is. Timestamp-less
// audio counts samples, and a bare count never notices lost frames,
// reconnect gaps or an audio clock running off the video clock: clients that
// sync by RTP (go2rtc, ffmpeg without RTCP) would play it ever further out of
// sync. So the count starts on the video clock (a non-authoritative
// timestamp) and, once it has drifted past audioDriftLimit for
// audioDriftHold, jumps forward over lost audio or drops frames while ahead.
func (p *audioPublisher) frameTimestamp(timestamp mediaTimestamp, sampleRate int, duration uint32) (uint32, bool) {
	expected, ok := rtpTimestampForMediaTime(timestamp, sampleRate)
	switch {
	case !ok:
		return p.nextTimestamp, true
	case timestamp.Authoritative:
		return expected, true
	}
	expected -= duration // the video clock reads at arrival, the frame's end
	if !p.aligned {
		p.aligned = true
		p.driftSinceUS = 0
		return expected, true
	}

	drift := int32(p.nextTimestamp - expected) //#nosec G115
	limit := int32(int64(sampleRate) * int64(audioDriftLimit) / int64(time.Second))
	if drift >= -limit && drift <= limit {
		p.driftSinceUS = 0
		return p.nextTimestamp, true
	}
	if p.driftSinceUS == 0 {
		p.driftSinceUS = timestamp.Microseconds
	}
	if timestamp.Microseconds-p.driftSinceUS < uint64(audioDriftHold.Microseconds()) {
		return p.nextTimestamp, true
	}
	if drift > 0 {
		return 0, false
	}
	log.Printf("audio realigned to video clock after %v drift", time.Duration(drift)*time.Second/time.Duration(sampleRate))
	p.driftSinceUS = 0
	return expected, true
}
