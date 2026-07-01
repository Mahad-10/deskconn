package deskconn

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/pion/rtcp"
	"github.com/pion/webrtc/v4"
	"github.com/pion/webrtc/v4/pkg/media"
	"github.com/pion/webrtc/v4/pkg/media/h264reader"
	"github.com/pion/webrtc/v4/pkg/media/oggreader"
	log "github.com/sirupsen/logrus"
	"github.com/xconnio/xconn-go"
)

const (
	ProcedureFileStreamTrack       = "io.xconn.deskconn.deskconnd.file.stream.track"
	ProcedureFileStreamTrackAnswer = "io.xconn.deskconn.deskconnd.file.stream.track.answer"
	ProcedureFileStreamStop        = "io.xconn.deskconn.deskconnd.file.stream.stop"

	videoFrameRate    = 30
	opusFrameDuration = 20 * time.Millisecond

	renegotiationTimeout = 30 * time.Second
	iceGatherTimeout     = 10 * time.Second
)

// PCLookup returns the WebRTC PeerConnection for a WAMP session, or nil.
type PCLookup func(wampSessionID uint64) *webrtc.PeerConnection

type trackSession struct {
	cancel  context.CancelFunc
	ctx     context.Context
	path    string
	senders map[string]*webrtc.RTPSender // "video" | "audio"
}

type renegotiatePending struct {
	answerCh chan webrtc.SessionDescription
}

// TrackStreamer manages per-session WebRTC media track streaming.
type TrackStreamer struct {
	mu                    sync.Mutex
	lookup                PCLookup
	sessions              map[uint64]*trackSession
	pendingRenegotiations map[uint64]*renegotiatePending
}

func newTrackStreamer(lookup PCLookup) *TrackStreamer {
	return &TrackStreamer{
		lookup:                lookup,
		sessions:              make(map[uint64]*trackSession),
		pendingRenegotiations: make(map[uint64]*renegotiatePending),
	}
}

func isVideoFileExt(name string) bool {
	ext := strings.ToLower(filepath.Ext(name))
	switch ext {
	case ".mp4", ".mkv", ".avi", ".mov", ".webm", ".flv", ".wmv", ".m4v", ".ts", ".3gp":
		return true
	}
	return false
}

// handleFileStreamTrack starts streaming a local file as WebRTC media track(s).
//
// First call (no existing session): performs SDP renegotiation by sending the
// new offer as a WAMP progress result. The client must respond by calling
// ProcedureFileStreamTrackAnswer with the SDP answer.
//
// Subsequent calls: reuses the existing sender via ReplaceTrack — no renegotiation.
//
// Args: (path string)
func (ts *TrackStreamer) handleFileStreamTrack(_ context.Context, inv *xconn.Invocation) *xconn.InvocationResult {
	path, err := inv.ArgString(0)
	if err != nil {
		return xconn.NewInvocationError(ErrInvalidArgument, "path required")
	}

	pc := ts.lookup(inv.Caller())
	if pc == nil {
		log.Errorf("filetrack: no WebRTC peer connection for caller %d", inv.Caller())
		return xconn.NewInvocationError(ErrOperationFailed, "no WebRTC peer connection for this session")
	}
	log.Infof("filetrack: stream request from caller %d, pc state=%s", inv.Caller(), pc.ConnectionState())
	for _, t := range pc.GetTransceivers() {
		log.Infof("filetrack:   transceiver kind=%s dir=%s sender=%v", t.Kind(), t.Direction(), t.Sender() != nil)
	}

	resolvedPath, err := resolveMediaPath(path)
	if err != nil {
		return xconn.NewInvocationError(ErrInvalidArgument, err.Error())
	}

	callerID := inv.Caller()

	ts.mu.Lock()
	if existing := ts.sessions[callerID]; existing != nil {
		existing.cancel()
	}
	ctx, cancel := context.WithCancel(context.Background())

	sess := &trackSession{
		cancel:  cancel,
		ctx:     ctx,
		path:    resolvedPath,
		senders: make(map[string]*webrtc.RTPSender),
	}

	isVideo := isVideoFileExt(resolvedPath)

	var videoTrack, audioTrack *webrtc.TrackLocalStaticSample

	if isVideo {
		videoTrack, err = webrtc.NewTrackLocalStaticSample(
			webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeH264}, "video", "deskconn-file",
		)
		if err != nil {
			ts.mu.Unlock()
			cancel()
			return xconn.NewInvocationError(ErrOperationFailed, fmt.Sprintf("create video track: %v", err))
		}
	}

	audioTrack, err = webrtc.NewTrackLocalStaticSample(
		webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeOpus}, "audio", "deskconn-file",
	)
	if err != nil {
		ts.mu.Unlock()
		cancel()
		return xconn.NewInvocationError(ErrOperationFailed, fmt.Sprintf("create audio track: %v", err))
	}

	existingSess := ts.sessions[callerID]
	isFirstStream := existingSess == nil

	if isFirstStream {
		// First stream: add tracks to the PC (reuses pre-negotiated sendonly transceivers).
		// AddTrack creates a sender but it won't send until after SDP renegotiation.
		if videoTrack != nil {
			sender, addErr := pc.AddTrack(videoTrack)
			if addErr != nil {
				ts.mu.Unlock()
				cancel()
				return xconn.NewInvocationError(ErrOperationFailed, fmt.Sprintf("add video track: %v", addErr))
			}
			sess.senders["video"] = sender
		}
		audioSender, addErr := pc.AddTrack(audioTrack)
		if addErr != nil {
			ts.mu.Unlock()
			cancel()
			return xconn.NewInvocationError(ErrOperationFailed, fmt.Sprintf("add audio track: %v", addErr))
		}
		sess.senders["audio"] = audioSender

		ts.sessions[callerID] = sess
		ts.mu.Unlock()

		// Renegotiate: create a new SDP offer that includes the added tracks.
		if err := ts.renegotiate(pc, callerID, inv); err != nil {
			cancel()
			ts.mu.Lock()
			delete(ts.sessions, callerID)
			ts.mu.Unlock()
			return xconn.NewInvocationError(ErrOperationFailed, fmt.Sprintf("renegotiation: %v", err))
		}
	} else {
		// Subsequent stream: reuse existing senders via ReplaceTrack.
		// We first replace with nil to reset pion's internal e.track pointer
		// (works around a pion bug where e.track is not updated on ReplaceTrack
		// when hasSent()==true, causing stale Unbind on the third+ call).
		if videoTrack != nil {
			if sender := existingSess.senders["video"]; sender != nil {
				if err := sender.ReplaceTrack(nil); err != nil {
					log.Warnf("filetrack: ReplaceTrack(nil) video: %v", err)
				}
				if err := sender.ReplaceTrack(videoTrack); err != nil {
					log.Warnf("filetrack: ReplaceTrack video: %v", err)
				}
				sess.senders["video"] = sender
			}
		}
		if sender := existingSess.senders["audio"]; sender != nil {
			if err := sender.ReplaceTrack(nil); err != nil {
				log.Warnf("filetrack: ReplaceTrack(nil) audio: %v", err)
			}
			if err := sender.ReplaceTrack(audioTrack); err != nil {
				log.Warnf("filetrack: ReplaceTrack audio: %v", err)
			}
			sess.senders["audio"] = sender
		}

		ts.sessions[callerID] = sess
		ts.mu.Unlock()
	}

	go ts.stream(ctx, cancel, resolvedPath, isVideo, videoTrack, audioTrack, callerID)
	go monitorFileStreamPeerConnection(ctx, pc, callerID)

	result := xconn.NewInvocationResult()
	if d := probeFileDuration(resolvedPath); d > 0 {
		result.Kwargs = map[string]any{"duration": d}
	}
	return result
}

// renegotiate creates a new SDP offer, sends it to the client as a progress
// result, waits for the answer via ProcedureFileStreamTrackAnswer, and applies
// the answer so pion can start the sender.
func (ts *TrackStreamer) renegotiate(pc *webrtc.PeerConnection, callerID uint64, inv *xconn.Invocation) error {
	if inv.SendProgress == nil {
		return fmt.Errorf("caller did not request progressive results (use callProgress on the client)")
	}

	offer, err := pc.CreateOffer(nil)
	if err != nil {
		return fmt.Errorf("CreateOffer: %w", err)
	}

	gatherComplete := webrtc.GatheringCompletePromise(pc)
	if err := pc.SetLocalDescription(offer); err != nil {
		return fmt.Errorf("SetLocalDescription: %w", err)
	}

	select {
	case <-gatherComplete:
		log.Debugf("filetrack: ICE gathering complete for renegotiation, caller=%d", callerID)
	case <-time.After(iceGatherTimeout):
		log.Warnf("filetrack: ICE gathering timeout, using partial SDP for caller=%d", callerID)
	}

	localDesc := pc.LocalDescription()
	offerJSON, err := json.Marshal(localDesc)
	if err != nil {
		return fmt.Errorf("marshal offer: %w", err)
	}

	pending := &renegotiatePending{answerCh: make(chan webrtc.SessionDescription, 1)}
	ts.mu.Lock()
	ts.pendingRenegotiations[callerID] = pending
	ts.mu.Unlock()

	log.Infof("filetrack: sending renegotiation offer to caller %d", callerID)
	if err := inv.SendProgress([]any{string(offerJSON)}, nil); err != nil {
		ts.mu.Lock()
		delete(ts.pendingRenegotiations, callerID)
		ts.mu.Unlock()
		return fmt.Errorf("SendProgress: %w", err)
	}

	var answer webrtc.SessionDescription
	select {
	case answer = <-pending.answerCh:
	case <-time.After(renegotiationTimeout):
		ts.mu.Lock()
		delete(ts.pendingRenegotiations, callerID)
		ts.mu.Unlock()
		return fmt.Errorf("waiting for answer from client")
	}

	ts.mu.Lock()
	delete(ts.pendingRenegotiations, callerID)
	ts.mu.Unlock()

	if err := pc.SetRemoteDescription(answer); err != nil {
		return fmt.Errorf("SetRemoteDescription: %w", err)
	}

	log.Infof("filetrack: renegotiation complete for caller %d", callerID)
	return nil
}

// handleFileStreamTrackAnswer receives the SDP answer from the client during
// a renegotiation triggered by handleFileStreamTrack.
//
// Args: (answer string) — JSON-encoded RTCSessionDescription
func (ts *TrackStreamer) handleFileStreamTrackAnswer(_ context.Context, inv *xconn.Invocation) *xconn.InvocationResult {
	answerStr, err := inv.ArgString(0)
	if err != nil {
		return xconn.NewInvocationError(ErrInvalidArgument, "answer SDP required")
	}

	var answer webrtc.SessionDescription
	if err := json.Unmarshal([]byte(answerStr), &answer); err != nil {
		return xconn.NewInvocationError(ErrInvalidArgument, fmt.Sprintf("invalid answer SDP: %v", err))
	}

	ts.mu.Lock()
	pending := ts.pendingRenegotiations[inv.Caller()]
	ts.mu.Unlock()

	if pending == nil {
		log.Warnf("filetrack: no pending renegotiation for caller %d", inv.Caller())
		return xconn.NewInvocationError(ErrOperationFailed, "no pending renegotiation for this session")
	}

	select {
	case pending.answerCh <- answer:
	default:
		log.Warnf("filetrack: answer channel full for caller %d", inv.Caller())
	}

	return xconn.NewInvocationResult()
}

func (ts *TrackStreamer) handleFileStreamStop(_ context.Context, inv *xconn.Invocation) *xconn.InvocationResult {
	ts.mu.Lock()
	sess := ts.sessions[inv.Caller()]
	ts.mu.Unlock()
	if sess != nil {
		sess.cancel()
	}
	return xconn.NewInvocationResult()
}

func (ts *TrackStreamer) stream(
	ctx context.Context,
	cancel context.CancelFunc,
	path string,
	isVideo bool,
	videoTrack, audioTrack *webrtc.TrackLocalStaticSample,
	callerID uint64,
) {
	defer func() {
		cancel()
		ts.mu.Lock()
		if s := ts.sessions[callerID]; s != nil && s.ctx == ctx {
			delete(ts.sessions, callerID)
		}
		ts.mu.Unlock()
	}()

	log.Infof("filetrack: starting stream path=%s isVideo=%v", path, isVideo)

	ts.mu.Lock()
	sess := ts.sessions[callerID]
	ts.mu.Unlock()

	if isVideo {
		// Start RTCP feedback reader independently — sender.Read() blocks until
		// the DTLS transport closes so it must NOT be counted in the WaitGroup.
		if sess != nil {
			if videoSender := sess.senders["video"]; videoSender != nil {
				go drainRTCPFeedback(ctx, videoSender, "video")
			}
		}
		var wg sync.WaitGroup
		wg.Add(2)
		go func() { defer wg.Done(); streamVideoH264(ctx, path, videoTrack) }()
		go func() { defer wg.Done(); streamAudioOpus(ctx, path, audioTrack) }()
		wg.Wait()
	} else {
		streamAudioOpus(ctx, path, audioTrack)
	}
	log.Infof("filetrack: stream finished path=%s", path)
}

// streamVideoH264 re-encodes the video to H264 Baseline Profile L3.1 at exactly
// videoFrameRate fps (matching the RTP timestamp increment used in WriteSample).
// Stream copy is avoided because the source frame rate may differ from
// videoFrameRate, which causes RTP timestamps to drift and Chrome's jitter
// buffer to never settle.
//
// -g 60 forces a keyframe every 60 frames (2 s at 30 fps) so Chrome can
// recover within 2 s even if an IDR was lost or a PLI was not honoured.
func streamVideoH264(ctx context.Context, path string, track *webrtc.TrackLocalStaticSample) {
	cmd := exec.CommandContext(ctx, "ffmpeg",
		"-re",
		"-y", "-i", path,
		"-c:v", "libx264",
		"-preset", "ultrafast",
		"-tune", "zerolatency",
		"-profile:v", "baseline",
		"-level:v", "3.1",
		"-pix_fmt", "yuv420p",
		"-g", "60",
		"-keyint_min", "60",
		"-sc_threshold", "0",
		"-forced-idr", "1",
		"-vf", "scale=1280:-2,fps=30",
		"-x264-params", "repeat-headers=1:aud=1:force-cfr=1",
		"-an",
		"-f", "h264",
		"pipe:1",
	)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		log.Errorf("filetrack: video pipe: %v", err)
		return
	}
	cmd.Stderr = newFFmpegLogger("video")
	if err := cmd.Start(); err != nil {
		log.Errorf("filetrack: ffmpeg video start: %v", err)
		return
	}
	log.Infof("filetrack: ffmpeg video started pid=%d", cmd.Process.Pid)
	defer func() { _ = cmd.Wait() }()

	reader, err := h264reader.NewReader(stdout)
	if err != nil {
		log.Errorf("filetrack: h264reader: %v", err)
		return
	}

	frameDuration := time.Second / videoFrameRate
	var au []byte
	var hasSlice bool
	var frameCount int
	var auNalCount int
	var auHasIDR bool
	var auHasSPS bool
	var auHasPPS bool
	var auHasAUD bool
	var sawAUD bool

	flush := func() {
		if len(au) == 0 {
			return
		}
		if wErr := track.WriteSample(media.Sample{Data: au, Duration: frameDuration}); wErr != nil {
			if ctx.Err() == nil {
				log.Warnf("filetrack: video WriteSample frame=%d: %v", frameCount, wErr)
			}
		} else {
			frameCount++
			if frameCount <= 10 || frameCount%60 == 0 {
				log.Debugf(
					"filetrack: video sent frame=%d auBytes=%d nalCount=%d hasAUD=%v hasIDR=%v hasSPS=%v hasPPS=%v",
					frameCount, len(au), auNalCount, auHasAUD, auHasIDR, auHasSPS, auHasPPS,
				)
			}
		}
		au = nil
		hasSlice = false
		auNalCount = 0
		auHasIDR = false
		auHasSPS = false
		auHasPPS = false
		auHasAUD = false
	}

	for {
		nal, nalErr := reader.NextNAL()
		if nalErr != nil {
			if nalErr != io.EOF && ctx.Err() == nil {
				log.Warnf("filetrack: h264 read: %v", nalErr)
			}
			flush()
			return
		}

		isSlice := nal.UnitType == h264reader.NalUnitTypeCodedSliceNonIdr ||
			nal.UnitType == h264reader.NalUnitTypeCodedSliceIdr

		isAUD := nal.UnitType == h264reader.NalUnitTypeAUD

		// Prefer access-unit delimiters when the encoder emits them. Fall back
		// to slice-boundary heuristics only if no AUD has been observed yet.
		if isAUD {
			sawAUD = true
			if len(au) > 0 {
				flush()
			}
		} else if !sawAUD && isSlice && hasSlice {
			flush()
		}

		if isSlice {
			hasSlice = true
		}
		auNalCount++
		switch nal.UnitType {
		case h264reader.NalUnitTypeAUD:
			auHasAUD = true
		case h264reader.NalUnitTypeSPS:
			auHasSPS = true
		case h264reader.NalUnitTypePPS:
			auHasPPS = true
		case h264reader.NalUnitTypeCodedSliceIdr:
			auHasIDR = true
		}

		// Append NAL unit with 4-byte start code.
		au = append(au, 0x00, 0x00, 0x00, 0x01)
		au = append(au, nal.Data...)
	}
}

// streamAudioOpus runs ffmpeg to encode audio to Opus/OGG and pushes Opus
// frames to track at 20 ms intervals.
func streamAudioOpus(ctx context.Context, path string, track *webrtc.TrackLocalStaticSample) {
	cmd := exec.CommandContext(ctx, "ffmpeg",
		"-re",
		"-y", "-i", path,
		"-c:a", "libopus",
		"-ar", "48000",
		"-b:a", "128k",
		"-vn",
		"-f", "ogg",
		"pipe:1",
	)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		log.Errorf("filetrack: audio pipe: %v", err)
		return
	}
	cmd.Stderr = newFFmpegLogger("audio")
	if err := cmd.Start(); err != nil {
		log.Errorf("filetrack: ffmpeg audio start: %v", err)
		return
	}
	log.Infof("filetrack: ffmpeg audio started pid=%d", cmd.Process.Pid)
	defer func() { _ = cmd.Wait() }()

	ogg, _, err := oggreader.NewWith(stdout)
	if err != nil {
		log.Errorf("filetrack: oggreader: %v", err)
		return
	}

	// oggreader.NewWith consumed page 1 (OpusHead). Page 2 is OpusTags (metadata);
	// skip it before sending real audio frames.
	var audioFrameCount int
	for {
		pageData, _, pageErr := ogg.ParseNextPage()

		// First page from the loop is always OpusTags — skip it.
		if audioFrameCount == 0 {
			audioFrameCount++
			if pageErr != nil {
				if ctx.Err() == nil {
					log.Warnf("filetrack: ogg OpusTags read: %v", pageErr)
				}
				return
			}
			continue
		}
		audioFrameCount++

		if pageErr != nil {
			if pageErr != io.EOF && ctx.Err() == nil {
				log.Warnf("filetrack: ogg read: %v", pageErr)
			}
			return
		}

		if audioFrameCount <= 11 || audioFrameCount%50 == 0 {
			log.Debugf("filetrack: audio frame=%d bytes=%d", audioFrameCount-1, len(pageData))
		}

		if err := track.WriteSample(media.Sample{Data: pageData, Duration: opusFrameDuration}); err != nil {
			if ctx.Err() == nil {
				log.Warnf("filetrack: audio WriteSample: %v", err)
			}
			return
		}
	}
}

// probeFileDuration returns the duration of a media file in seconds using
// ffprobe, or 0 if probing fails.
func probeFileDuration(path string) float64 {
	out, err := exec.Command("ffprobe",
		"-v", "error",
		"-show_entries", "format=duration",
		"-of", "default=noprint_wrappers=1:nokey=1",
		path,
	).Output()
	if err != nil {
		return 0
	}
	d, err := strconv.ParseFloat(strings.TrimSpace(string(out)), 64)
	if err != nil || d <= 0 {
		return 0
	}
	return d
}

// ffmpegLogger captures ffmpeg's stderr and re-emits it at debug level in
// batches so it appears in the server log without flooding it.
type ffmpegLogger struct{ label string }

func newFFmpegLogger(label string) *ffmpegLogger { return &ffmpegLogger{label: label} }

func (l *ffmpegLogger) Write(p []byte) (int, error) {
	for _, line := range bytes.Split(bytes.TrimRight(p, "\n"), []byte("\n")) {
		if len(bytes.TrimSpace(line)) > 0 {
			log.Debugf("ffmpeg[%s]: %s", l.label, line)
		}
	}
	return len(p), nil
}

// drainRTCPFeedback reads RTCP packets from a sender and logs PLI/NACK requests.
// This is diagnostic — we don't yet act on PLIs. Chrome sending PLIs means it
// lost the keyframe reference and is waiting for a new IDR. With -g 60 we now
// produce an IDR every 2 s so Chrome recovers automatically.
func drainRTCPFeedback(ctx context.Context, sender *webrtc.RTPSender, label string) {
	buf := make([]byte, 1500)
	for {
		if ctx.Err() != nil {
			return
		}
		n, _, err := sender.Read(buf)
		if err != nil {
			if ctx.Err() == nil {
				log.Debugf("filetrack: rtcp %s read: %v", label, err)
			}
			return
		}
		pkts, parseErr := rtcp.Unmarshal(buf[:n])
		if parseErr != nil {
			continue
		}
		for _, pkt := range pkts {
			switch pkt.(type) {
			case *rtcp.PictureLossIndication:
				log.Infof("filetrack: RTCP PLI received for %s — Chrome lost keyframe reference", label)
			case *rtcp.FullIntraRequest:
				log.Infof("filetrack: RTCP FIR received for %s", label)
			case *rtcp.TransportLayerNack:
				log.Debugf("filetrack: RTCP NACK received for %s", label)
			}
		}
	}
}

func monitorFileStreamPeerConnection(ctx context.Context, pc *webrtc.PeerConnection, callerID uint64) {
	ticker := time.NewTicker(2 * time.Second)
	defer ticker.Stop()

	lastConnState := pc.ConnectionState()
	lastICEState := pc.ICEConnectionState()

	log.Infof(
		"filetrack: monitor start caller=%d connState=%s iceState=%s senders=%d transceivers=%d",
		callerID, lastConnState, lastICEState, len(pc.GetSenders()), len(pc.GetTransceivers()),
	)

	for {
		select {
		case <-ctx.Done():
			log.Infof("filetrack: monitor stop caller=%d ctx done", callerID)
			return
		case <-ticker.C:
			connState := pc.ConnectionState()
			iceState := pc.ICEConnectionState()
			if connState != lastConnState || iceState != lastICEState {
				log.Infof(
					"filetrack: pc state change caller=%d connState=%s->%s iceState=%s->%s senders=%d transceivers=%d",
					callerID, lastConnState, connState, lastICEState, iceState,
					len(pc.GetSenders()), len(pc.GetTransceivers()),
				)
				lastConnState = connState
				lastICEState = iceState
			} else {
				log.Debugf(
					"filetrack: pc heartbeat caller=%d connState=%s iceState=%s senders=%d transceivers=%d",
					callerID, connState, iceState, len(pc.GetSenders()), len(pc.GetTransceivers()),
				)
			}
		}
	}
}

func resolveMediaPath(remotePath string) (string, error) {
	homeDir, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("get home dir: %w", err)
	}
	var resolved string
	if filepath.IsAbs(remotePath) {
		resolved = remotePath
	} else {
		resolved = filepath.Join(homeDir, remotePath)
	}
	if _, err := os.Stat(resolved); err != nil {
		return "", fmt.Errorf("file not found: %s", resolved)
	}
	return resolved, nil
}
