package main

import (
	"bytes"
	"context"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/ebitengine/oto/v3"
	"github.com/pion/rtp"
	"github.com/pion/webrtc/v3"
	"github.com/pion/webrtc/v3/pkg/media"
	"gopkg.in/hraban/opus.v2"
)

// AES67ToWHIPConverter converts AES67 streams to WHIP
type AES67ToWHIPConverter struct {
	// AES67 receiver configuration
	multicastAddr string
	port          int
	conn          *net.UDPConn

	// WHIP configuration
	whipEndpoint string
	authToken    string
	streamName   string

	// WebRTC configuration
	peerConnection *webrtc.PeerConnection
	audioTrack     *webrtc.TrackLocalStaticSample

	// Audio processing
	audioBuffer    *AudioBuffer
	audioConverter *AudioConverter
	opusEncoder    *opus.Encoder

	// Debug audio output
	debugAudio      bool
	otoContext      *oto.Context
	audioPlayer     *oto.Player
	audioPipeWriter *io.PipeWriter

	// Control
	ctx    context.Context
	cancel context.CancelFunc

	// Connection management
	connectionMutex sync.Mutex

	// Statistics
	packetsReceived    uint64
	audioFramesCreated uint64
	audioFramesSent    uint64
	startTime          time.Time
	lastSequence       uint16
	missedPackets      uint64
}

// AudioBuffer manages incoming audio samples
type AudioBuffer struct {
	samples    []int16
	mutex      sync.RWMutex
	bufferSize int
}

// AudioConverter handles audio format conversion
type AudioConverter struct {
	// Currently only supports L24 -> int16 conversion
}

// NewAES67ToWHIPConverter creates a new converter
func NewAES67ToWHIPConverter(multicastAddr string, port int, whipEndpoint, authToken, streamName string, debugAudio bool) *AES67ToWHIPConverter {
	ctx, cancel := context.WithCancel(context.Background())
	return &AES67ToWHIPConverter{
		multicastAddr:  multicastAddr,
		port:           port,
		whipEndpoint:   whipEndpoint,
		authToken:      authToken,
		streamName:     streamName,
		debugAudio:     debugAudio,
		ctx:            ctx,
		cancel:         cancel,
		startTime:      time.Now(),
		audioBuffer:    NewAudioBuffer(4800), // 100ms buffer at 48kHz stereo for low latency
		audioConverter: NewAudioConverter(),
	}
}

// NewAudioBuffer creates a new audio buffer
func NewAudioBuffer(bufferSize int) *AudioBuffer {
	return &AudioBuffer{
		samples:    make([]int16, 0, bufferSize),
		bufferSize: bufferSize,
	}
}

// NewAudioConverter creates a new audio converter
func NewAudioConverter() *AudioConverter {
	return &AudioConverter{}
}

// Start begins the conversion process
func (c *AES67ToWHIPConverter) Start() error {
	log.Printf("Starting AES67 to WHIP converter")
	log.Printf("Input: %s:%d", c.multicastAddr, c.port)
	log.Printf("Output: %s (stream: %s)", c.whipEndpoint, c.streamName)

	// Set up Opus encoder for WebRTC
	if err := c.setupOpusEncoder(); err != nil {
		return fmt.Errorf("failed to setup Opus encoder: %v", err)
	}

	// Set up WebRTC
	if err := c.setupWebRTC(); err != nil {
		return fmt.Errorf("failed to setup WebRTC: %v", err)
	}

	// Set up AES67 receiver
	if err := c.setupAES67Receiver(); err != nil {
		return fmt.Errorf("failed to setup AES67 receiver: %v", err)
	}

	// Set up debug audio output if enabled
	if c.debugAudio {
		if err := c.setupDebugAudio(); err != nil {
			log.Printf("Warning: Failed to setup debug audio: %v", err)
		} else {
			log.Printf("Debug audio output enabled: 48kHz, 2ch (stereo), 16-bit LE")
		}
	}

	// Connect to WHIP endpoint
	if err := c.connectToWHIP(); err != nil {
		return fmt.Errorf("failed to connect to WHIP endpoint: %v", err)
	}

	// Start audio processing
	go c.audioProcessingLoop()

	// Start packet reception
	go c.receiveLoop()

	// Start statistics reporting
	go c.statisticsLoop()

	// Connection monitoring removed - let WebRTC handle its own lifecycle

	log.Printf("AES67 to WHIP converter started successfully")
	return nil
}

// setupOpusEncoder initializes the Opus encoder for WebRTC audio
func (c *AES67ToWHIPConverter) setupOpusEncoder() error {
	// Create Opus encoder: 48kHz, 2 channels (stereo), Opus application for audio
	encoder, err := opus.NewEncoder(48000, 2, opus.AppAudio)
	if err != nil {
		return fmt.Errorf("failed to create Opus encoder: %v", err)
	}

	// Set bitrate to 128 kbps for good quality stereo audio
	if err := encoder.SetBitrate(128000); err != nil {
		return fmt.Errorf("failed to set Opus bitrate: %v", err)
	}

	c.opusEncoder = encoder
	log.Printf("Opus encoder initialized: 48kHz, stereo, 128 kbps")
	return nil
}

// setupWebRTC configures the WebRTC peer connection according to WHIP spec
func (c *AES67ToWHIPConverter) setupWebRTC() error {
	// Create MediaEngine
	mediaEngine := &webrtc.MediaEngine{}
	if err := mediaEngine.RegisterDefaultCodecs(); err != nil {
		return err
	}

	// Use minimal SettingEngine - let WebRTC use defaults like browsers do
	settingEngine := webrtc.SettingEngine{}

	// Configure DTLS and SRTP for WHIP compliance
	// Bundle and RTCP mux will be configured in the peer connection config

	// Create API with MediaEngine and SettingEngine
	api := webrtc.NewAPI(
		webrtc.WithMediaEngine(mediaEngine),
		webrtc.WithSettingEngine(settingEngine),
	)

	// Use browser-like WebRTC configuration - simple and reliable
	config := webrtc.Configuration{
		ICEServers: []webrtc.ICEServer{
			{URLs: []string{"stun:stun.l.google.com:19302"}},
		},
	}

	var err error
	c.peerConnection, err = api.NewPeerConnection(config)
	if err != nil {
		return err
	}

	// Create audio track
	c.audioTrack, err = webrtc.NewTrackLocalStaticSample(
		webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeOpus},
		"audio",
		c.streamName,
	)
	if err != nil {
		return err
	}

	// Add track to peer connection
	_, err = c.peerConnection.AddTrack(c.audioTrack)
	if err != nil {
		return err
	}

	// Set up connection state handlers for essential monitoring
	c.peerConnection.OnConnectionStateChange(func(state webrtc.PeerConnectionState) {
		log.Printf("WebRTC connection: %s", state.String())
		if state == webrtc.PeerConnectionStateFailed || state == webrtc.PeerConnectionStateClosed {
			log.Printf("WebRTC connection lost - audio streaming stopped")
		}
	})

	c.peerConnection.OnICEConnectionStateChange(func(state webrtc.ICEConnectionState) {
		log.Printf("ICE connection: %s", state.String())
		if state == webrtc.ICEConnectionStateFailed {
			log.Printf("ICE connection failed - network connectivity issues")
		} else if state == webrtc.ICEConnectionStateDisconnected {
			log.Printf("ICE connection lost - attempting to reconnect")
		} else if state == webrtc.ICEConnectionStateConnected {
			log.Printf("ICE connection established successfully")
		} else if state == webrtc.ICEConnectionStateCompleted {
			log.Printf("ICE connection completed - optimal path found")
		}
	})

	// Enhanced ICE candidate logging for debugging
	candidateCount := 0
	c.peerConnection.OnICECandidate(func(candidate *webrtc.ICECandidate) {
		if candidate == nil {
			log.Printf("ICE candidate gathering complete (found %d candidates)", candidateCount)
			return
		}
		candidateCount++
		log.Printf("ICE candidate %d: %s (%s:%s)", candidateCount, candidate.Typ.String(), candidate.Protocol.String(), candidate.Address)
	})

	return nil
}

// setupAES67Receiver sets up the AES67 UDP receiver
func (c *AES67ToWHIPConverter) setupAES67Receiver() error {
	// Resolve UDP address
	addr, err := net.ResolveUDPAddr("udp", fmt.Sprintf("%s:%d", c.multicastAddr, c.port))
	if err != nil {
		return fmt.Errorf("failed to resolve UDP address: %v", err)
	}

	// Create UDP connection
	c.conn, err = net.ListenUDP("udp", addr)
	if err != nil {
		return fmt.Errorf("failed to create UDP connection: %v", err)
	}

	// Join multicast group if it's a multicast address
	if ip := net.ParseIP(c.multicastAddr); ip != nil && ip.IsMulticast() {
		if err := c.joinMulticast(ip); err != nil {
			return fmt.Errorf("failed to join multicast group: %v", err)
		}
		log.Printf("Joined multicast group: %s", c.multicastAddr)
	}

	return nil
}

// joinMulticast joins the multicast group
func (c *AES67ToWHIPConverter) joinMulticast(groupIP net.IP) error {
	interfaces, err := net.Interfaces()
	if err != nil {
		return err
	}

	for _, iface := range interfaces {
		if iface.Flags&net.FlagUp == 0 || iface.Flags&net.FlagMulticast == 0 {
			continue
		}

		addr, err := net.ResolveUDPAddr("udp", fmt.Sprintf("%s:%d", groupIP.String(), c.port))
		if err != nil {
			continue
		}

		conn, err := net.ListenMulticastUDP("udp", &iface, addr)
		if err != nil {
			continue
		}

		if c.conn != nil {
			c.conn.Close()
		}
		c.conn = conn
		break
	}

	return nil
}

// setupDebugAudio initializes audio output for debugging
func (c *AES67ToWHIPConverter) setupDebugAudio() error {
	// Initialize oto context for audio playback - stereo to match AES67
	op := &oto.NewContextOptions{
		SampleRate:   48000,                   // AES67 standard sample rate
		ChannelCount: 2,                       // Stereo to match AES67 stream
		Format:       oto.FormatSignedInt16LE, // 16-bit signed little-endian
	}

	otoContext, ready, err := oto.NewContext(op)
	if err != nil {
		return fmt.Errorf("failed to create oto context: %v", err)
	}
	c.otoContext = otoContext

	// Wait for the context to be ready
	<-ready

	// Create a streaming audio pipe
	pipeReader, pipeWriter := io.Pipe()
	c.audioPipeWriter = pipeWriter
	c.audioPlayer = c.otoContext.NewPlayer(pipeReader)
	c.audioPlayer.Play()

	return nil
}

// connectToWHIP establishes WHIP connection
func (c *AES67ToWHIPConverter) connectToWHIP() error {
	// Create standard offer - let WebRTC use defaults
	offer, err := c.peerConnection.CreateOffer(nil)
	if err != nil {
		return fmt.Errorf("failed to create offer: %v", err)
	}

	// SDP offer generated successfully

	// Set local description - this starts ICE gathering
	if err := c.peerConnection.SetLocalDescription(offer); err != nil {
		return fmt.Errorf("failed to set local description: %v", err)
	}

	// Wait for ICE gathering to complete - check current state first to avoid race
	if c.peerConnection.ICEGatheringState() == webrtc.ICEGatheringStateComplete {
		log.Printf("ICE gathering already complete")
	} else {
		// Set up completion channel and wait
		gatherComplete := make(chan struct{})
		c.peerConnection.OnICEGatheringStateChange(func(state webrtc.ICEGathererState) {
			log.Printf("ICE gathering: %s", state.String())
			if state == webrtc.ICEGathererStateComplete {
				close(gatherComplete)
			}
		})

		// Wait with timeout
		select {
		case <-gatherComplete:
			log.Printf("ICE gathering completed")
		case <-time.After(3 * time.Second):
			log.Printf("ICE gathering timeout, proceeding anyway")
		}
	}

	// Send WHIP request
	client := &http.Client{Timeout: 10 * time.Second}

	req, err := http.NewRequest("POST", c.whipEndpoint, bytes.NewReader([]byte(offer.SDP)))
	if err != nil {
		return fmt.Errorf("failed to create WHIP request: %v", err)
	}

	req.Header.Set("Content-Type", "application/sdp")
	if c.authToken != "" {
		req.Header.Set("Authorization", "Bearer "+c.authToken)
	}

	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("failed to send WHIP request: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusCreated {
		body, _ := io.ReadAll(resp.Body)
		return fmt.Errorf("WHIP request failed with status %d: %s", resp.StatusCode, string(body))
	}

	// Read answer SDP
	answerSDP, err := io.ReadAll(resp.Body)
	if err != nil {
		return fmt.Errorf("failed to read answer SDP: %v", err)
	}

	// SDP answer received successfully

	// Clean up the SDP answer to remove potential duplicate fingerprints
	cleanedSDP := c.cleanSDPAnswer(string(answerSDP), offer.SDP)

	// Set remote description
	answer := webrtc.SessionDescription{
		Type: webrtc.SDPTypeAnswer,
		SDP:  cleanedSDP,
	}

	if err := c.peerConnection.SetRemoteDescription(answer); err != nil {
		return fmt.Errorf("failed to set remote description: %v", err)
	}

	log.Printf("Successfully connected to WHIP endpoint")
	return nil
}

// cleanSDPAnswer removes duplicate or conflicting fingerprints from the answer SDP
func (c *AES67ToWHIPConverter) cleanSDPAnswer(answerSDP, offerSDP string) string {
	// Import strings package for string manipulation
	lines := strings.Split(answerSDP, "\n")
	var cleanedLines []string
	var fingerprintSeen bool

	// Extract our fingerprint from the offer
	offerLines := strings.Split(offerSDP, "\n")
	var ourFingerprint string
	for _, line := range offerLines {
		if strings.HasPrefix(line, "a=fingerprint:") {
			ourFingerprint = line
			break
		}
	}

	// Process answer lines, removing duplicate fingerprints
	for _, line := range lines {
		if strings.HasPrefix(line, "a=fingerprint:") {
			// Skip our own fingerprint if it appears in the answer
			if line == ourFingerprint {
				continue
			}
			// Only allow one fingerprint line
			if fingerprintSeen {
				continue
			}
			fingerprintSeen = true
		}
		cleanedLines = append(cleanedLines, line)
	}

	return strings.Join(cleanedLines, "\n")
}

// receiveLoop handles incoming AES67 packets
func (c *AES67ToWHIPConverter) receiveLoop() {
	buffer := make([]byte, 1500)

	for {
		select {
		case <-c.ctx.Done():
			return
		default:
			c.conn.SetReadDeadline(time.Now().Add(100 * time.Millisecond))

			n, addr, err := c.conn.ReadFromUDP(buffer)
			if err != nil {
				if netErr, ok := err.(net.Error); ok && netErr.Timeout() {
					continue
				}
				log.Printf("Error reading UDP packet: %v", err)
				continue
			}

			c.handlePacket(buffer[:n], addr)
		}
	}
}

// handlePacket processes received AES67 packets
func (c *AES67ToWHIPConverter) handlePacket(data []byte, _ *net.UDPAddr) {
	c.packetsReceived++

	// Parse RTP packet
	var rtpPacket rtp.Packet
	if err := rtpPacket.Unmarshal(data); err != nil {
		log.Printf("Failed to parse RTP packet: %v", err)
		return
	}

	// Track sequence numbers for packet loss detection
	if c.packetsReceived == 1 {
		// First packet - initialize sequence tracking
		c.lastSequence = rtpPacket.SequenceNumber
	} else if c.packetsReceived > 1 {
		// Reject duplicate packets (same sequence number)
		if rtpPacket.SequenceNumber == c.lastSequence {
			return
		}

		// Reject old packets (sequence number less than expected)
		expectedSeq := c.lastSequence + 1
		if rtpPacket.SequenceNumber < expectedSeq {
			// Handle wraparound case - only reject if it's really old
			seqDiff := expectedSeq - rtpPacket.SequenceNumber
			if seqDiff < 32768 { // Less than half the sequence space = old packet
				return
			}
		}

		if rtpPacket.SequenceNumber != expectedSeq {
			// Calculate missed packets with proper wraparound handling
			var missed uint64
			if rtpPacket.SequenceNumber > expectedSeq {
				missed = uint64(rtpPacket.SequenceNumber - expectedSeq)
			} else {
				// Handle sequence number wraparound (16-bit counter)
				missed = uint64(65536 - uint32(expectedSeq) + uint32(rtpPacket.SequenceNumber))
			}
			// Only count as missed if it's a reasonable gap (not initial startup artifacts)
			if missed < 1000 {
				c.missedPackets += missed
			}
		}
		c.lastSequence = rtpPacket.SequenceNumber
	}

	// Convert audio data and add to buffer
	if err := c.processAudioPacket(&rtpPacket); err != nil {
		log.Printf("Failed to process audio packet: %v", err)
	}
}

// processAudioPacket converts and buffers audio data
func (c *AES67ToWHIPConverter) processAudioPacket(rtpPacket *rtp.Packet) error {
	// Convert raw audio data to int16 samples
	samples, err := c.audioConverter.ConvertToSamples(rtpPacket.Payload, rtpPacket.PayloadType)
	if err != nil {
		return err
	}

	// Log audio processing status occasionally
	if c.packetsReceived%10000 == 0 {
		log.Printf("Audio processing: %d packets received, %d samples per packet",
			c.packetsReceived, len(samples))
	}

	// Add samples to buffer
	c.audioBuffer.AddSamples(samples)

	return nil
}

// audioProcessingLoop processes buffered audio and sends to WebRTC
func (c *AES67ToWHIPConverter) audioProcessingLoop() {
	ticker := time.NewTicker(10 * time.Millisecond) // 10ms frames for Opus
	defer ticker.Stop()

	for {
		select {
		case <-c.ctx.Done():
			return
		case <-ticker.C:
			c.processBufferedAudio()
		}
	}
}

// processBufferedAudio processes audio for both WebRTC (Opus-encoded) and debug output (raw PCM)
func (c *AES67ToWHIPConverter) processBufferedAudio() {
	samples := c.audioBuffer.GetSamples(960) // 10ms at 48kHz stereo (960 samples = 480 per channel)
	if samples == nil {
		return // Not enough samples for a frame
	}

	// Track audio frame creation
	c.audioFramesCreated++

	// Path 1: WebRTC (needs Opus encoding)
	c.processWebRTCAudio(samples)

	// Path 2: Debug audio output (raw PCM for system soundcard)
	if c.debugAudio {
		c.processDebugAudio(samples)
	}
}

// processWebRTCAudio encodes samples to Opus and sends to WebRTC track
func (c *AES67ToWHIPConverter) processWebRTCAudio(samples []int16) {
	// Encode with Opus (directly from int16 samples)
	opusData := make([]byte, 4000) // Maximum Opus frame size
	n, err := c.opusEncoder.Encode(samples, opusData)
	if err != nil {
		log.Printf("Failed to encode audio with Opus: %v", err)
		return
	}

	// Create media sample with Opus-encoded data
	sample := media.Sample{
		Data:     opusData[:n],          // Only use the actual encoded bytes
		Duration: time.Millisecond * 10, // 10ms frames for lower latency
	}

	// Use lock to safely access connection during potential restarts
	c.connectionMutex.Lock()
	defer c.connectionMutex.Unlock()

	// Check if connection and track exist before writing
	if c.peerConnection == nil || c.audioTrack == nil {
		return // Connection is being restarted
	}

	connectionState := c.peerConnection.ConnectionState()

	// Write to WebRTC track only if connection is established
	if connectionState == webrtc.PeerConnectionStateConnected {
		if err := c.audioTrack.WriteSample(sample); err != nil {
			// Log write errors occasionally to avoid spam
			if c.audioFramesSent%1000 == 0 {
				log.Printf("Failed to write Opus sample to WebRTC: %v", err)
			}
		} else {
			c.audioFramesSent++
		}
	} else {
		// Log connection state issues occasionally
		if c.audioFramesCreated%1000 == 0 {
			log.Printf("Not sending audio - WebRTC state: %s", connectionState.String())
		}
	}
}

// processDebugAudio outputs raw PCM to system soundcard (non-blocking)
func (c *AES67ToWHIPConverter) processDebugAudio(samples []int16) {
	if c.audioPipeWriter == nil {
		return
	}

	// Convert samples to PCM bytes for debug audio (little-endian for oto)
	debugAudioData := make([]byte, len(samples)*2)
	for i, sample := range samples {
		debugAudioData[i*2] = byte(sample & 0xFF)          // LSB first (little-endian)
		debugAudioData[i*2+1] = byte((sample >> 8) & 0xFF) // MSB second
	}

	// Non-blocking write: use goroutine to prevent audio pipeline blocking
	go func() {
		c.audioPipeWriter.Write(debugAudioData)
	}()
}

// ConvertToSamples converts raw audio data to int16 samples
func (ac *AudioConverter) ConvertToSamples(data []byte, payloadType uint8) ([]int16, error) {
	// Force L24 conversion - discovered AES67 stream is actually 24-bit despite PT=97
	return ac.convertL24ToSamples(data), nil
}

// convertL16ToSamples converts L16 (16-bit linear PCM) to samples
// AES67 uses network byte order (big-endian)
func (ac *AudioConverter) convertL16ToSamples(data []byte) []int16 {
	samples := make([]int16, len(data)/2)
	for i := 0; i < len(samples); i++ {
		// Network byte order (big-endian): MSB first
		samples[i] = (int16(data[i*2]) << 8) | int16(data[i*2+1])
	}
	return samples
}

// convertL24ToSamples converts L24 (24-bit linear PCM) to 16-bit samples with soft limiting
// Processes stereo audio directly (no mono-to-stereo conversion)
func (ac *AudioConverter) convertL24ToSamples(data []byte) []int16 {
	samples := make([]int16, len(data)/3)
	for i := 0; i < len(samples); i++ {
		// AES67 L24 is network byte order (big-endian)
		sample24 := (int32(data[i*3]) << 16) | (int32(data[i*3+1]) << 8) | int32(data[i*3+2])

		// Sign extend if negative (MSB is sign bit) - extend 24-bit to 32-bit signed
		if sample24&0x800000 != 0 {
			sample24 |= ^int32(0xFFFFFF) // Proper sign extension: set upper 8 bits to 1 for negative numbers
		}

		// Convert 24-bit to 16-bit with proper scaling
		sample24 = sample24 >> 8 // Convert to 16-bit range (24-16=8 bits)

		// Soft limit to prevent hard clipping
		if sample24 > 32767 {
			sample24 = 32767
		} else if sample24 < -32768 {
			sample24 = -32768
		}

		samples[i] = int16(sample24)
	}

	return samples
}

// AddSamples adds samples to the buffer
func (ab *AudioBuffer) AddSamples(samples []int16) {
	ab.mutex.Lock()
	defer ab.mutex.Unlock()

	ab.samples = append(ab.samples, samples...)

	// Keep buffer size manageable
	if len(ab.samples) > ab.bufferSize*2 {
		ab.samples = ab.samples[len(ab.samples)-ab.bufferSize:]
	}
}

// GetSamples retrieves and removes samples from the buffer
func (ab *AudioBuffer) GetSamples(count int) []int16 {
	ab.mutex.Lock()
	defer ab.mutex.Unlock()

	if len(ab.samples) < count {
		return nil
	}

	samples := make([]int16, count)
	copy(samples, ab.samples[:count])
	ab.samples = ab.samples[count:]

	return samples
}

// connectionMonitorLoop monitors connection state and detects stuck connections
func (c *AES67ToWHIPConverter) connectionMonitorLoop() {
	ticker := time.NewTicker(5 * time.Second) // Check every 5 seconds for faster detection
	defer ticker.Stop()

	var stuckCount int

	for {
		select {
		case <-c.ctx.Done():
			return
		case <-ticker.C:
			connectionState := c.peerConnection.ConnectionState()
			iceState := c.peerConnection.ICEConnectionState()

			// Just monitor connection state without interference
			if connectionState == webrtc.PeerConnectionStateConnecting &&
				iceState == webrtc.ICEConnectionStateChecking {
				stuckCount++
				if stuckCount == 1 {
					log.Printf("ICE connectivity checks in progress...")
				} else if stuckCount >= 6 { // Log if stuck for 30+ seconds
					log.Printf("ICE connectivity checks taking unusually long (%ds)", stuckCount*5)
				}
			} else if connectionState == webrtc.PeerConnectionStateConnected {
				if stuckCount > 0 {
					log.Printf("Connection established after %ds", stuckCount*5)
				}
				stuckCount = 0
			} else if connectionState == webrtc.PeerConnectionStateFailed {
				log.Printf("Connection failed permanently")
				stuckCount = 0
			} else {
				stuckCount = 0
			}
		}
	}
}

// statisticsLoop reports conversion statistics
func (c *AES67ToWHIPConverter) statisticsLoop() {
	ticker := time.NewTicker(10 * time.Second)
	defer ticker.Stop()

	for {
		select {
		case <-c.ctx.Done():
			return
		case <-ticker.C:
			c.reportStatistics()
		}
	}
}

// restartConnection closes current WebRTC connection and creates a new one with different strategies
func (c *AES67ToWHIPConverter) restartConnection() {
	c.connectionMutex.Lock()
	defer c.connectionMutex.Unlock()

	log.Printf("Restarting WebRTC connection...")

	// Close current connection
	if c.peerConnection != nil {
		c.peerConnection.Close()
	}

	// Variable delay to avoid thundering herd and let network settle
	// Random delay between 500ms-2000ms to spread out retry attempts
	delay := time.Duration(500+(time.Now().UnixNano()%1500)) * time.Millisecond
	time.Sleep(delay)

	// Recreate WebRTC connection
	if err := c.setupWebRTC(); err != nil {
		log.Printf("Failed to recreate WebRTC connection: %v", err)
		return
	}

	// Reconnect to WHIP endpoint
	if err := c.connectToWHIP(); err != nil {
		log.Printf("Failed to reconnect to WHIP endpoint: %v", err)
		return
	}

	log.Printf("WebRTC connection restarted successfully")
}

// reportStatistics logs current statistics
func (c *AES67ToWHIPConverter) reportStatistics() {
	duration := time.Since(c.startTime)
	packetsPerSecond := float64(c.packetsReceived) / duration.Seconds()

	// Calculate packet loss percentage
	totalExpected := c.packetsReceived + c.missedPackets
	lossPercentage := float64(0)
	if totalExpected > 0 {
		lossPercentage = float64(c.missedPackets) / float64(totalExpected) * 100
	}

	log.Printf("=== AES67 to WHIP Statistics ===")
	log.Printf("Runtime: %v", duration.Round(time.Second))
	log.Printf("AES67 packets received: %d (%.1f pps)", c.packetsReceived, packetsPerSecond)
	log.Printf("Missed packets: %d (%.2f%% loss)", c.missedPackets, lossPercentage)
	log.Printf("Audio frames created: %d, sent to WebRTC: %d", c.audioFramesCreated, c.audioFramesSent)
	log.Printf("WebRTC connection state: %s", c.peerConnection.ConnectionState().String())
	log.Printf("ICE connection state: %s", c.peerConnection.ICEConnectionState().String())
}

// Stop gracefully stops the converter
func (c *AES67ToWHIPConverter) Stop() {
	log.Println("Stopping AES67 to WHIP converter...")
	c.cancel()

	if c.conn != nil {
		c.conn.Close()
	}

	if c.peerConnection != nil {
		c.peerConnection.Close()
	}

	// Clean up debug audio
	if c.audioPipeWriter != nil {
		c.audioPipeWriter.Close()
	}
	if c.audioPlayer != nil {
		// Audio player cleanup is automatic in oto/v3
	}

	c.reportStatistics()
}

func main() {
	var (
		multicastAddr = flag.String("addr", "239.69.83.1", "AES67 multicast address")
		port          = flag.Int("port", 5004, "AES67 UDP port")
		whipEndpoint  = flag.String("whip", "", "WHIP endpoint URL (required)")
		authToken     = flag.String("auth", "", "Authentication token for WHIP")
		streamName    = flag.String("stream", "aes67-audio", "Stream name/ID")
		debugAudio    = flag.Bool("debug-audio", false, "Output audio to system soundcard for debugging")
		help          = flag.Bool("help", false, "Show help message")
	)

	flag.Parse()

	if *help {
		fmt.Println("AES67 to WHIP Converter")
		fmt.Println("Converts AES67 audio streams to WHIP (WebRTC-HTTP Ingestion Protocol)")
		fmt.Println()
		flag.PrintDefaults()
		fmt.Println()
		fmt.Println("Examples:")
		fmt.Println("  ./aes67-to-whip -whip https://ingest.example.com/whip -addr 239.255.1.100")
		fmt.Println("  ./aes67-to-whip -whip https://ingest.example.com/whip -auth token123 -stream live-audio")
		fmt.Println("  ./aes67-to-whip -whip https://ingest.example.com/whip -debug-audio")
		os.Exit(0)
	}

	if *whipEndpoint == "" {
		log.Fatal("WHIP endpoint URL is required (use -whip)")
	}

	converter := NewAES67ToWHIPConverter(*multicastAddr, *port, *whipEndpoint, *authToken, *streamName, *debugAudio)

	// Set up signal handling
	sigChan := make(chan os.Signal, 1)
	signal.Notify(sigChan, syscall.SIGINT, syscall.SIGTERM)

	// Start the converter
	if err := converter.Start(); err != nil {
		log.Fatalf("Failed to start converter: %v", err)
	}

	// Wait for shutdown signal
	<-sigChan
	log.Println("Received shutdown signal")
	converter.Stop()
}
