package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"syscall"
	"time"

	"github.com/ebitengine/oto/v3"
	"github.com/pion/webrtc/v3"
	"gopkg.in/hraban/opus.v2"
)

// Simple WebRTC client that logs audio frames and data messages
type Client struct {
	pc             *webrtc.PeerConnection
	ctx            context.Context
	cancel         context.CancelFunc
	serverURL      string
	sessionID      string
	audioCtx       *oto.Context
	currentTrackID string
	audioPlayer    *oto.Player
	audioWriter    *io.PipeWriter
	trackCancel    context.CancelFunc
}

// DataChannelMessage represents messages on the data channel
type DataChannelMessage struct {
	Type     string      `json:"type"`
	Endpoint string      `json:"endpoint,omitempty"`
	Payload  interface{} `json:"payload,omitempty"`
	From     string      `json:"from,omitempty"`
	To       string      `json:"to,omitempty"`
}

// API structures for your actual intercom API
type CreateSessionRequest struct {
	ProductionID int    `json:"productionId"`
	LineID       int    `json:"lineId"`
	Username     string `json:"username"`
}

type CreateSessionResponse struct {
	SDP       string `json:"sdp"`
	SessionID string `json:"sessionId"`
}

type UpdateSessionRequest struct {
	SDPAnswer string `json:"sdpAnswer"`
}

func main() {
	log.SetFlags(log.LstdFlags | log.Lshortfile)

	if len(os.Args) < 5 {
		log.Println("=== WebRTC Intercom Client ===")
		log.Println("Usage: ./intercom-client <server-url> <production-id> <line-id> <username>")
		log.Println("Example: ./intercom-client https://intercom.julusian.dev 1 5 faraday")
		os.Exit(1)
	}

	serverURL := os.Args[1]
	productionID, _ := strconv.Atoi(os.Args[2])
	lineID, _ := strconv.Atoi(os.Args[3])
	username := os.Args[4]

	// Create client with server URL
	client, err := NewClient(serverURL)
	if err != nil {
		log.Fatal("Failed to create client:", err)
	}
	defer client.Close()

	// Handle Ctrl+C
	sigChan := make(chan os.Signal, 1)
	signal.Notify(sigChan, syscall.SIGINT, syscall.SIGTERM)
	go func() {
		<-sigChan
		log.Println("Shutting down...")
		client.Close()
		os.Exit(0)
	}()

	log.Printf("=== Creating session on %s ===", serverURL)

	// Create session and connect using HTTP signaling
	if err := client.CreateAndConnectSession(productionID, lineID, username); err != nil {
		log.Fatal("Failed to create session:", err)
	}

	log.Println("✅ Connected! Listening for audio frames and data messages...")
	log.Println("Press Ctrl+C to exit")

	// Wait for shutdown
	<-client.ctx.Done()
}

func NewClient(serverURL string) (*Client, error) {
	ctx, cancel := context.WithCancel(context.Background())

	// Create MediaEngine and configure for passive setup
	mediaEngine := &webrtc.MediaEngine{}
	if err := mediaEngine.RegisterDefaultCodecs(); err != nil {
		cancel()
		return nil, err
	}

	// Create SettingEngine to configure DTLS role
	settingEngine := webrtc.SettingEngine{}
	settingEngine.SetAnsweringDTLSRole(webrtc.DTLSRoleServer) // This makes us passive

	// Create API with custom settings
	api := webrtc.NewAPI(webrtc.WithMediaEngine(mediaEngine), webrtc.WithSettingEngine(settingEngine))

	// Create peer connection
	config := webrtc.Configuration{
		ICEServers: []webrtc.ICEServer{
			{URLs: []string{"stun:stun.l.google.com:19302"}},
		},
	}

	pc, err := api.NewPeerConnection(config)
	if err != nil {
		cancel()
		return nil, err
	}

	// Initialize audio context for playback
	audioCtx, readyChan, err := oto.NewContext(&oto.NewContextOptions{
		SampleRate:   48000, // Opus typically uses 48kHz
		ChannelCount: 2,     // Stereo
		Format:       oto.FormatSignedInt16LE,
	})
	if err != nil {
		cancel()
		pc.Close()
		return nil, fmt.Errorf("failed to create audio context: %v", err)
	}

	// Wait for audio context to be ready
	<-readyChan

	client := &Client{
		pc:        pc,
		ctx:       ctx,
		cancel:    cancel,
		serverURL: serverURL,
		audioCtx:  audioCtx,
	}

	client.setupHandlers()
	return client, nil
}

func (c *Client) setupHandlers() {
	// Connection state logging
	c.pc.OnConnectionStateChange(func(s webrtc.PeerConnectionState) {
		log.Printf("Connection state: %v", s)
	})

	c.pc.OnICEConnectionStateChange(func(s webrtc.ICEConnectionState) {
		log.Printf("ICE connection state: %v", s)
	})

	// Handle incoming tracks (audio/video)
	c.pc.OnTrack(func(track *webrtc.TrackRemote, receiver *webrtc.RTPReceiver) {
		log.Printf("📺 Track received: ID=%s, Kind=%s, Codec=%s",
			track.ID(), track.Kind(), track.Codec().MimeType)

		if track.Kind() == webrtc.RTPCodecTypeAudio {
			c.handleNewAudioTrack(track)
		}
	})

	// Handle data channels
	c.pc.OnDataChannel(func(d *webrtc.DataChannel) {
		log.Printf("📡 Data channel opened: %s", d.Label())

		d.OnMessage(func(msg webrtc.DataChannelMessage) {
			c.handleDataChannelMessage(msg)
		})
	})

	// Create our own data channel too
	dc, err := c.pc.CreateDataChannel("client-data", &webrtc.DataChannelInit{})
	if err == nil {
		dc.OnOpen(func() {
			log.Printf("📤 Our data channel opened")
		})
		dc.OnMessage(func(msg webrtc.DataChannelMessage) {
			c.handleDataChannelMessage(msg)
		})
	}
}

func (c *Client) handleNewAudioTrack(track *webrtc.TrackRemote) {
	// Stop any existing audio track first
	c.stopCurrentAudioTrack()

	log.Printf("🎵 Starting new audio track: %s", track.ID())
	c.currentTrackID = track.ID()

	// Create a cancellable context for this specific track
	trackCtx, trackCancel := context.WithCancel(c.ctx)
	c.trackCancel = trackCancel

	go c.handleAudioTrack(track, trackCtx)
}

func (c *Client) stopCurrentAudioTrack() {
	if c.currentTrackID != "" {
		log.Printf("🛑 Stopping current audio track: %s", c.currentTrackID)

		// Cancel the current track's context
		if c.trackCancel != nil {
			c.trackCancel()
		}

		// Close current audio player and writer
		if c.audioPlayer != nil {
			c.audioPlayer.Close()
			c.audioPlayer = nil
		}
		if c.audioWriter != nil {
			c.audioWriter.Close()
			c.audioWriter = nil
		}

		// Give a moment for cleanup
		time.Sleep(100 * time.Millisecond)

		c.currentTrackID = ""
	}
}

func (c *Client) handleAudioTrack(track *webrtc.TrackRemote, trackCtx context.Context) {
	log.Printf("🎵 Starting to handle audio track: %s", track.ID())
	frameCount := 0

	// Create Opus decoder - 48kHz stereo
	opusDecoder, err := opus.NewDecoder(48000, 2)
	if err != nil {
		log.Printf("❌ Failed to create Opus decoder: %v", err)
		return
	}

	// Create a pipe for streaming audio data
	audioReader, audioWriter := io.Pipe()
	c.audioWriter = audioWriter // Store reference for cleanup

	// Create audio player with the reader
	audioPlayer := c.audioCtx.NewPlayer(audioReader)
	c.audioPlayer = audioPlayer // Store reference for cleanup
	audioPlayer.Play()
	log.Printf("🔊 Started audio playback for track %s", track.ID())

	// Start a goroutine to handle audio writing
	go func() {
		defer func() {
			log.Printf("🎵 Audio handler for track %s finished", track.ID())
			audioWriter.Close()
			audioPlayer.Close()
		}()

		for {
			select {
			case <-trackCtx.Done():
				log.Printf("🎵 Track %s context cancelled", track.ID())
				return
			case <-c.ctx.Done():
				log.Printf("🎵 Client context cancelled for track %s", track.ID())
				return
			default:
				packet, _, err := track.ReadRTP()
				if err != nil {
					if trackCtx.Err() != nil {
						// Context was cancelled, this is expected
						return
					}
					log.Printf("❌ Error reading RTP from track %s: %v", track.ID(), err)
					return
				}

				frameCount++

				// Decode Opus payload to PCM
				if len(packet.Payload) > 0 {
					// Create PCM buffer for decoded samples (stereo, up to 960 samples per frame)
					pcmSamples := make([]int16, 960*2) // 960 samples * 2 channels

					// Decode Opus to int16 PCM samples
					samplesDecoded, err := opusDecoder.Decode(packet.Payload, pcmSamples)
					if err != nil {
						log.Printf("❌ Opus decode error for track %s: %v", track.ID(), err)
						continue
					}

					// Convert int16 samples to byte array for audio output
					// Only use the actual decoded samples, not the full buffer
					actualSamples := pcmSamples[:samplesDecoded*2]  // samplesDecoded is per channel, so *2 for stereo
					audioData := make([]byte, len(actualSamples)*2) // 2 bytes per int16 sample
					for i, sample := range actualSamples {
						audioData[i*2] = byte(sample)        // Low byte
						audioData[i*2+1] = byte(sample >> 8) // High byte
					}

					// Write PCM data to audio player
					_, writeErr := audioWriter.Write(audioData)
					if writeErr != nil {
						if trackCtx.Err() != nil {
							// Context was cancelled, this is expected
							return
						}
						log.Printf("❌ Error writing audio for track %s: %v", track.ID(), writeErr)
						return
					}
				}

				// Log every 100th frame to reduce spam
				if frameCount%100 == 0 {
					log.Printf("🎵 Audio milestone: %d frames decoded and played from track %s",
						frameCount, track.ID())
				}
			}
		}
	}()
}

func (c *Client) handleDataChannelMessage(msg webrtc.DataChannelMessage) {
	log.Printf("📨 Data message received: %d bytes", len(msg.Data))

	// Try to parse as JSON
	var dcMsg DataChannelMessage
	if err := json.Unmarshal(msg.Data, &dcMsg); err != nil {
		log.Printf("📨 Raw data: %s", string(msg.Data))
		return
	}

	// Log structured message
	log.Printf("📨 Message type: %s", dcMsg.Type)
	if dcMsg.Endpoint != "" {
		log.Printf("📨 Endpoint: %s", dcMsg.Endpoint)
	}
	if dcMsg.From != "" && dcMsg.To != "" {
		log.Printf("📨 From: %s → To: %s", dcMsg.From, dcMsg.To)
	}
	if dcMsg.Payload != nil {
		payloadBytes, _ := json.Marshal(dcMsg.Payload)
		log.Printf("📨 Payload: %s", string(payloadBytes))
	}

	// Handle specific message types
	switch dcMsg.Type {
	case "DominantSpeaker":
		log.Printf("🗣️  Dominant speaker: %s", dcMsg.Endpoint)
	case "EndpointMessage":
		log.Printf("💬 Endpoint message from %s to %s", dcMsg.From, dcMsg.To)
	default:
		log.Printf("📨 Unknown message type: %s", dcMsg.Type)
	}
}

func (c *Client) HandleOffer(sdpOffer string) (string, error) {
	log.Println("📋 Processing SDP offer...")

	// Pre-create audio transceivers with sendrecv direction to ensure we generate SSRCs
	// The server expects SSRCs for each audio media section
	for i := 0; i < 6; i++ { // Create 6 audio transceivers to match typical offer
		trackLocal, err := webrtc.NewTrackLocalStaticSample(webrtc.RTPCodecCapability{
			MimeType: "audio/opus",
		}, fmt.Sprintf("audio-local-%d", i), fmt.Sprintf("stream-local-%d", i))
		if err != nil {
			log.Printf("Warning: failed to create audio track %d: %v", i, err)
			continue
		}

		_, err = c.pc.AddTransceiverFromTrack(trackLocal, webrtc.RtpTransceiverInit{
			Direction: webrtc.RTPTransceiverDirectionSendrecv,
		})
		if err != nil {
			log.Printf("Warning: failed to add audio transceiver %d: %v", i, err)
		} else {
			log.Printf("📋 Added audio transceiver %d with sendrecv direction", i)
		}
	}

	// Set remote description
	err := c.pc.SetRemoteDescription(webrtc.SessionDescription{
		Type: webrtc.SDPTypeOffer,
		SDP:  sdpOffer,
	})
	if err != nil {
		return "", fmt.Errorf("failed to set remote description: %v", err)
	}

	// Create answer with passive setup
	answer, err := c.pc.CreateAnswer(&webrtc.AnswerOptions{})
	if err != nil {
		return "", fmt.Errorf("failed to create answer: %v", err)
	}

	// Set local description
	err = c.pc.SetLocalDescription(answer)
	if err != nil {
		return "", fmt.Errorf("failed to set local description: %v", err)
	}

	log.Println("📋 Waiting for ICE gathering...")

	// Wait for ICE gathering
	gatherComplete := make(chan struct{})
	c.pc.OnICEGatheringStateChange(func(s webrtc.ICEGathererState) {
		if s == webrtc.ICEGathererStateComplete {
			close(gatherComplete)
		}
	})

	select {
	case <-gatherComplete:
		log.Println("✅ ICE gathering complete")
	case <-time.After(5 * time.Second):
		log.Println("⚠️  ICE gathering timeout (continuing anyway)")
	}

	return c.pc.LocalDescription().SDP, nil
}

// CreateAndConnectSession creates a new session and connects using HTTP signaling
func (c *Client) CreateAndConnectSession(productionID, lineID int, username string) error {
	log.Printf("🔗 Creating session: production=%d, line=%d, user=%s", productionID, lineID, username)

	// Create session and get SDP offer
	sessionResp, err := c.createSession(productionID, lineID, username)
	if err != nil {
		return fmt.Errorf("failed to create session: %v", err)
	}

	log.Printf("📥 Got session: %s", sessionResp.SessionID)
	log.Printf("📥 SDP Offer received:\n%s", sessionResp.SDP)

	// Process the offer and create answer
	sdpAnswer, err := c.HandleOffer(sessionResp.SDP)
	if err != nil {
		return fmt.Errorf("failed to handle SDP offer: %v", err)
	}

	// Store session ID for cleanup
	c.sessionID = sessionResp.SessionID

	// Send answer back to server (like TypeScript API.patchAudioSession)
	if err := c.sendSdpAnswerToServer(sessionResp.SessionID, sdpAnswer); err != nil {
		return fmt.Errorf("failed to send SDP answer: %v", err)
	}

	log.Println("📤 Sent SDP answer to server")

	// Start heartbeat
	go c.startHeartbeat()

	return nil
}

// createSession creates a new session and returns SDP offer
func (c *Client) createSession(productionID, lineID int, username string) (*CreateSessionResponse, error) {
	url := fmt.Sprintf("%s/manager/api/v1/session/", c.serverURL)

	log.Printf("📞 POST %s", url)

	request := CreateSessionRequest{
		ProductionID: productionID,
		LineID:       lineID,
		Username:     username,
	}

	jsonData, err := json.Marshal(request)
	if err != nil {
		return nil, err
	}

	req, err := http.NewRequestWithContext(c.ctx, "POST", url, bytes.NewBuffer(jsonData))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")

	client := &http.Client{Timeout: 10 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusCreated {
		body, _ := io.ReadAll(resp.Body)
		return nil, fmt.Errorf("server returned %d: %s", resp.StatusCode, body)
	}

	var sessionResp CreateSessionResponse
	if err := json.NewDecoder(resp.Body).Decode(&sessionResp); err != nil {
		return nil, fmt.Errorf("failed to decode response: %v", err)
	}

	return &sessionResp, nil
}

// sendSdpAnswerToServer sends SDP answer back to server (matches TypeScript API.patchAudioSession)
func (c *Client) sendSdpAnswerToServer(sessionID, sdpAnswer string) error {
	url := fmt.Sprintf("%s/manager/api/v1/session/%s", c.serverURL, sessionID)

	log.Printf("📤 PATCH %s", url)

	request := UpdateSessionRequest{
		SDPAnswer: sdpAnswer,
	}

	jsonData, err := json.Marshal(request)
	if err != nil {
		return err
	}

	log.Printf("📤 Request body: %s", string(jsonData))
	log.Printf("📤 SDP Answer being sent:\n%s", sdpAnswer)

	req, err := http.NewRequestWithContext(c.ctx, "PATCH", url, bytes.NewBuffer(jsonData))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")

	client := &http.Client{Timeout: 10 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusNoContent {
		body, _ := io.ReadAll(resp.Body)
		return fmt.Errorf("server returned %d: %s", resp.StatusCode, body)
	}

	return nil
}

// startHeartbeat sends heartbeat requests every 10 seconds
func (c *Client) startHeartbeat() {
	ticker := time.NewTicker(10 * time.Second)
	defer ticker.Stop()

	for {
		select {
		case <-c.ctx.Done():
			return
		case <-ticker.C:
			if err := c.sendHeartbeat(); err != nil {
				log.Printf("❤️ Heartbeat failed: %v", err)
			}
		}
	}
}

// sendHeartbeat sends a GET request to the heartbeat endpoint
func (c *Client) sendHeartbeat() error {
	if c.sessionID == "" {
		return fmt.Errorf("no session ID")
	}

	url := fmt.Sprintf("%s/manager/api/v1/heartbeat/%s", c.serverURL, c.sessionID)

	req, err := http.NewRequestWithContext(c.ctx, "GET", url, nil)
	if err != nil {
		return err
	}

	client := &http.Client{Timeout: 5 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("heartbeat failed with status %d", resp.StatusCode)
	}

	log.Printf("❤️ Heartbeat sent")
	return nil
}

// deleteSession performs cleanup by deleting the session
func (c *Client) deleteSession() error {
	if c.sessionID == "" {
		return nil // No session to delete
	}

	url := fmt.Sprintf("%s/manager/api/v1/session/%s", c.serverURL, c.sessionID)

	log.Printf("🗑️ DELETE %s", url)

	// Create a fresh timeout context for cleanup, independent of the main context
	// This ensures cleanup can complete even if the main context is canceled
	cleanupCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	req, err := http.NewRequestWithContext(cleanupCtx, "DELETE", url, nil)
	if err != nil {
		return err
	}

	client := &http.Client{Timeout: 10 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusNoContent {
		body, _ := io.ReadAll(resp.Body)
		return fmt.Errorf("delete session failed %d: %s", resp.StatusCode, body)
	}

	log.Printf("🗑️ Session deleted")
	return nil
}

func (c *Client) Close() error {
	c.cancel()

	// Clean up current audio track
	c.stopCurrentAudioTrack()

	// Clean up session on the server
	if err := c.deleteSession(); err != nil {
		log.Printf("Failed to delete session: %v", err)
	}

	if c.pc != nil {
		return c.pc.Close()
	}
	return nil
}
