package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"net"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/pion/rtp"
)

// AES67Receiver handles receiving and logging AES67 audio streams
type AES67Receiver struct {
	multicastAddr string
	port          int
	conn          *net.UDPConn
	ctx           context.Context
	cancel        context.CancelFunc

	// Statistics
	packetsReceived uint64
	bytesReceived   uint64
	startTime       time.Time
	lastSequence    uint16
	missedPackets   uint64
}

// AudioFrame represents a decoded audio frame
type AudioFrame struct {
	Timestamp    uint32
	SequenceNum  uint16
	PayloadType  uint8
	Data         []byte
	SampleRate   uint32
	Channels     uint8
	SampleFormat string
}

// NewAES67Receiver creates a new AES67 receiver
func NewAES67Receiver(multicastAddr string, port int) *AES67Receiver {
	ctx, cancel := context.WithCancel(context.Background())
	return &AES67Receiver{
		multicastAddr: multicastAddr,
		port:          port,
		ctx:           ctx,
		cancel:        cancel,
		startTime:     time.Now(),
	}
}

// Start begins listening for AES67 streams
func (r *AES67Receiver) Start() error {
	// Resolve the UDP address
	addr, err := net.ResolveUDPAddr("udp", fmt.Sprintf("%s:%d", r.multicastAddr, r.port))
	if err != nil {
		return fmt.Errorf("failed to resolve UDP address: %v", err)
	}

	// Create UDP connection
	r.conn, err = net.ListenUDP("udp", addr)
	if err != nil {
		return fmt.Errorf("failed to create UDP connection: %v", err)
	}

	// Join multicast group if it's a multicast address
	if ip := net.ParseIP(r.multicastAddr); ip != nil && ip.IsMulticast() {
		if err := r.joinMulticast(ip); err != nil {
			return fmt.Errorf("failed to join multicast group: %v", err)
		}
		log.Printf("Joined multicast group: %s", r.multicastAddr)
	}

	log.Printf("AES67 receiver started, listening on %s:%d", r.multicastAddr, r.port)

	// Start packet reception loop
	go r.receiveLoop()

	// Start statistics reporting
	go r.statisticsLoop()

	return nil
}

// joinMulticast joins the multicast group
func (r *AES67Receiver) joinMulticast(groupIP net.IP) error {
	// Get all network interfaces
	interfaces, err := net.Interfaces()
	if err != nil {
		return err
	}

	// Join multicast group on all suitable interfaces
	for _, iface := range interfaces {
		if iface.Flags&net.FlagUp == 0 || iface.Flags&net.FlagMulticast == 0 {
			continue
		}

		addr, err := net.ResolveUDPAddr("udp", fmt.Sprintf("%s:%d", groupIP.String(), r.port))
		if err != nil {
			continue
		}

		conn, err := net.ListenMulticastUDP("udp", &iface, addr)
		if err != nil {
			continue
		}

		// Use the first successful connection
		if r.conn != nil {
			r.conn.Close()
		}
		r.conn = conn
		break
	}

	return nil
}

// receiveLoop handles incoming packets
func (r *AES67Receiver) receiveLoop() {
	buffer := make([]byte, 1500) // Standard MTU size

	for {
		select {
		case <-r.ctx.Done():
			return
		default:
			// Set read timeout to allow context cancellation
			r.conn.SetReadDeadline(time.Now().Add(100 * time.Millisecond))

			n, addr, err := r.conn.ReadFromUDP(buffer)
			if err != nil {
				if netErr, ok := err.(net.Error); ok && netErr.Timeout() {
					continue // Timeout is expected
				}
				log.Printf("Error reading UDP packet: %v", err)
				continue
			}

			r.handlePacket(buffer[:n], addr)
		}
	}
}

// handlePacket processes a received RTP packet
func (r *AES67Receiver) handlePacket(data []byte, addr *net.UDPAddr) {
	r.packetsReceived++
	r.bytesReceived += uint64(len(data))

	// Parse RTP packet
	var rtpPacket rtp.Packet
	if err := rtpPacket.Unmarshal(data); err != nil {
		log.Printf("Failed to parse RTP packet: %v", err)
		return
	}

	// Check for missed packets
	if r.packetsReceived > 1 {
		expectedSeq := r.lastSequence + 1
		if rtpPacket.SequenceNumber != expectedSeq {
			missed := uint64(rtpPacket.SequenceNumber - expectedSeq)
			if rtpPacket.SequenceNumber < expectedSeq {
				// Handle sequence number wraparound
				missed = uint64(uint32(65536) - uint32(expectedSeq) + uint32(rtpPacket.SequenceNumber))
			}
			r.missedPackets += missed
			log.Printf("Missed %d packet(s), expected seq %d, got %d", missed, expectedSeq, rtpPacket.SequenceNumber)
		}
	}
	r.lastSequence = rtpPacket.SequenceNumber

	// Create audio frame from RTP packet
	frame := r.parseAudioFrame(&rtpPacket)

	// Log packet details
	r.logPacket(&rtpPacket, frame, addr)
}

// parseAudioFrame extracts audio information from RTP packet
func (r *AES67Receiver) parseAudioFrame(rtpPacket *rtp.Packet) *AudioFrame {
	frame := &AudioFrame{
		Timestamp:   rtpPacket.Timestamp,
		SequenceNum: rtpPacket.SequenceNumber,
		PayloadType: rtpPacket.PayloadType,
		Data:        rtpPacket.Payload,
	}

	// Determine audio format based on payload type (AES67 common formats)
	switch rtpPacket.PayloadType {
	case 96: // L24 (24-bit linear PCM)
		frame.SampleFormat = "L24"
		frame.SampleRate = 48000 // AES67 standard
		frame.Channels = 2       // Stereo
	case 97: // L16 (16-bit linear PCM)
		frame.SampleFormat = "L16"
		frame.SampleRate = 48000
		frame.Channels = 2
	case 11: // L16 mono
		frame.SampleFormat = "L16"
		frame.SampleRate = 44100
		frame.Channels = 1
	default:
		frame.SampleFormat = "Unknown"
		frame.SampleRate = 48000 // Default assumption
		frame.Channels = 2
	}

	return frame
}

// logPacket logs detailed information about the received packet
func (r *AES67Receiver) logPacket(rtpPacket *rtp.Packet, frame *AudioFrame, addr *net.UDPAddr) {
	log.Printf("RTP Packet [Seq: %d, TS: %d, PT: %d, SSRC: %d, Size: %d bytes, From: %s]",
		rtpPacket.SequenceNumber,
		rtpPacket.Timestamp,
		rtpPacket.PayloadType,
		rtpPacket.SSRC,
		len(rtpPacket.Payload),
		addr.String())

	log.Printf("Audio Frame [Format: %s, Rate: %dHz, Channels: %d, Samples: %d]",
		frame.SampleFormat,
		frame.SampleRate,
		frame.Channels,
		len(frame.Data)/(int(frame.Channels)*getBytesPerSample(frame.SampleFormat)))
}

// getBytesPerSample returns bytes per sample for the given format
func getBytesPerSample(format string) int {
	switch format {
	case "L24":
		return 3
	case "L16":
		return 2
	case "L8":
		return 1
	default:
		return 2 // Default to 16-bit
	}
}

// statisticsLoop periodically reports reception statistics
func (r *AES67Receiver) statisticsLoop() {
	ticker := time.NewTicker(10 * time.Second)
	defer ticker.Stop()

	for {
		select {
		case <-r.ctx.Done():
			return
		case <-ticker.C:
			r.reportStatistics()
		}
	}
}

// reportStatistics logs current reception statistics
func (r *AES67Receiver) reportStatistics() {
	duration := time.Since(r.startTime)
	packetsPerSecond := float64(r.packetsReceived) / duration.Seconds()
	bytesPerSecond := float64(r.bytesReceived) / duration.Seconds()

	log.Printf("=== Statistics ===")
	log.Printf("Runtime: %v", duration.Round(time.Second))
	log.Printf("Packets received: %d (%.1f pps)", r.packetsReceived, packetsPerSecond)
	log.Printf("Bytes received: %d (%.1f Bps, %.1f kbps)",
		r.bytesReceived, bytesPerSecond, bytesPerSecond*8/1000)
	log.Printf("Missed packets: %d (%.2f%%)",
		r.missedPackets, float64(r.missedPackets)/float64(r.packetsReceived+r.missedPackets)*100)
}

// Stop gracefully stops the receiver
func (r *AES67Receiver) Stop() {
	log.Println("Stopping AES67 receiver...")
	r.cancel()
	if r.conn != nil {
		r.conn.Close()
	}
	r.reportStatistics()
}

func main() {
	var (
		multicastAddr = flag.String("addr", "239.69.83.1", "Multicast address to listen on")
		port          = flag.Int("port", 5004, "UDP port to listen on")
		help          = flag.Bool("help", false, "Show help message")
	)

	flag.Parse()

	if *help {
		fmt.Println("AES67 Audio Stream Receiver")
		fmt.Println("Receives and logs AES67 audio streams over RTP")
		fmt.Println()
		flag.PrintDefaults()
		os.Exit(0)
	}

	log.Printf("Starting AES67 receiver (addr: %s, port: %d)", *multicastAddr, *port)

	receiver := NewAES67Receiver(*multicastAddr, *port)

	// Set up signal handling
	sigChan := make(chan os.Signal, 1)
	signal.Notify(sigChan, syscall.SIGINT, syscall.SIGTERM)

	// Start the receiver
	if err := receiver.Start(); err != nil {
		log.Fatalf("Failed to start receiver: %v", err)
	}

	// Wait for shutdown signal
	<-sigChan
	log.Println("Received shutdown signal")
	receiver.Stop()
}
