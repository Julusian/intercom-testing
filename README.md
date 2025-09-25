# Intercom Go Test Project

This project contains multiple Go applications for audio streaming and intercom testing:

1. **Intercom WebRTC Client** - A complete WebRTC client using the [Pion WebRTC](https://github.com/pion/webrtc) library for intercom systems
2. **AES67 Audio Stream Receiver** - A dedicated receiver for logging and monitoring AES67 audio streams over RTP
3. **AES67 to WHIP Converter** - Converts AES67 audio streams to WHIP (WebRTC-HTTP Ingestion Protocol) for streaming to WebRTC endpoints

## Features

- **Complete WebRTC Audio Client** - Receives and plays audio streams in real-time
- **HTTP Signaling** - Full session management with create/patch/heartbeat/delete endpoints
- **Real-time Audio Playback** - Opus decoding with speaker output via oto/v3
- **Data Channel Support** - Receives and processes intercom control messages
- **Session Management** - Automatic session creation, heartbeat, and cleanup
- **Graceful Shutdown** - Proper session deletion and resource cleanup on Ctrl+C

## Dependencies

The client requires system Opus libraries for audio decoding:

### Ubuntu/Debian

```bash
sudo apt install libopus-dev libopusfile-dev pkg-config
```

### Other Systems

Install the equivalent Opus development libraries for your distribution.

## Installation

```bash
# Clone and build
git clone <repository>
cd intercom-go-test
go build
```

## Usage

### Command Line

```bash
./intercom-go-client <server-url> <production-id> <line-id> <username>
```

### Example

```bash
./intercom-go-client https://intercom.julusian.dev 1 5 faraday
```

### Parameters

- **server-url** - Your intercom server base URL (e.g., `https://intercom.julusian.dev`)
- **production-id** - Production ID number (e.g., `1`)
- **line-id** - Line ID number (e.g., `5`)
- **username** - Your username for the session (e.g., `faraday`)

## How It Works

The client implements a complete WebRTC intercom session:

### Session Flow

1. **Session Creation** - `POST /manager/api/v1/session/` with production ID, line ID, and username
2. **SDP Offer Processing** - Receives SDP offer from server response
3. **SDP Answer Generation** - Creates WebRTC answer with passive DTLS role and multiple audio transceivers
4. **Answer Submission** - `PATCH /manager/api/v1/session/{id}` sends SDP answer back to server
5. **WebRTC Connection** - ICE negotiation and DTLS handshake establish connection
6. **Audio Streaming** - Receives Opus-encoded audio frames and decodes to speakers
7. **Heartbeat Maintenance** - `GET /manager/api/v1/heartbeat/{id}` every 10 seconds
8. **Session Cleanup** - `DELETE /manager/api/v1/session/{id}` on shutdown

### Audio Pipeline

1. **RTP Reception** - Receives Opus-encoded RTP packets via WebRTC
2. **Opus Decoding** - Uses `gopkg.in/hraban/opus.v2` to decode to 48kHz stereo PCM
3. **Audio Output** - Streams PCM data to speakers via `github.com/ebitengine/oto/v3`

## Output

The client provides real-time logging during operation:

### Connection Establishment

```
🔗 Creating session: production=1, line=5, user=faraday
📥 Got session: f4c1bcf2-ad58-44da-8a53-4a1814c214ba
📋 Processing SDP offer...
📤 Sent SDP answer to server
✅ Connected! Listening for audio frames and data messages...
```

### Audio Streaming

```
📺 Track received: ID=125e083f-d2df-4b66-a40f-51a393f26b57, Kind=audio, Codec=audio/opus
🎵 Starting to handle audio track: 125e083f-d2df-4b66-a40f-51a393f26b57
🔊 Started audio playback for track 125e083f-d2df-4b66-a40f-51a393f26b57
🎵 Audio milestone: 100 frames decoded and played from track 125e083f-d2df-4b66-a40f-51a393f26b57
🎵 Audio milestone: 200 frames decoded and played from track 125e083f-d2df-4b66-a40f-51a393f26b57
```

### Data Channel Messages

```
📤 Our data channel opened
📨 Data message received: 77 bytes
📨 Message type: DominantSpeaker
🗣️  Dominant speaker: ceb43da7-b72a-40aa-b039-57598384dd01
📨 Message type: LastN
```

### Heartbeat & Cleanup

```
❤️ Heartbeat sent
🗑️ DELETE https://intercom.julusian.dev/manager/api/v1/session/f4c1bcf2-ad58-44da-8a53-4a1814c214ba
🗑️ Session deleted
```

## Architecture

### Core Components

- **Client Struct** - Main client with WebRTC peer connection and audio context
- **HTTP Signaling** - Complete REST API integration for session management
- **Audio Pipeline** - Opus decoder → PCM conversion → Speaker output
- **Data Channels** - Bidirectional control message handling
- **Session Management** - Automatic heartbeat and graceful cleanup

### Key Functions

- `NewClient()` - Initializes WebRTC peer connection and audio context
- `CreateAndConnectSession()` - Full session creation and WebRTC setup
- `handleAudioTrack()` - Real-time audio decoding and playback
- `handleDataChannelMessage()` - Processes intercom control messages
- `deleteSession()` - Clean session teardown with independent timeout context

## Technical Details

### WebRTC Configuration

- **DTLS Role**: Passive (server role) for compatibility
- **ICE Servers**: Google STUN server for NAT traversal
- **Audio Transceivers**: Multiple sendrecv transceivers for proper SSRC generation
- **Codecs**: Opus audio codec support

### Audio Configuration

- **Sample Rate**: 48kHz (Opus standard)
- **Channels**: Stereo (2 channels)
- **Format**: Signed 16-bit little-endian PCM
- **Decoder**: C-based libopus via gopkg.in/hraban/opus.v2

## Dependencies

- [Pion WebRTC v3](https://github.com/pion/webrtc) - WebRTC implementation
- [Ebitengine Oto v3](https://github.com/ebitengine/oto) - Cross-platform audio output
- [Hraban Opus v2](https://gopkg.in/hraban/opus.v2) - Opus audio codec (requires libopus)

## Troubleshooting

### Audio Issues

- Ensure system Opus libraries are installed
- Check audio device availability and permissions
- Verify 48kHz stereo audio format support

### Connection Issues

- Verify server URL and network connectivity
- Check firewall settings for WebRTC traffic
- Confirm production ID, line ID, and username parameters

### Session Issues

- Monitor session creation and heartbeat logs
- Verify API endpoint availability
- Check for proper session cleanup on shutdown
