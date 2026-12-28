package dlna

import (
	"fmt"
	"log"
	"net"
	"strings"
	"sync"
	"time"
)

const (
	ssdpMulticastAddr = "239.255.255.250:1900"
	ssdpServerSig     = "OS/Windows/10.0 UPnP/1.0 DLNADOC/1.50"
)

var ssdpUSNs = []string{
	"upnp:rootdevice",
	"urn:schemas-upnp-org:device:MediaRenderer:1",
	"urn:schemas-upnp-org:service:AVTransport:1",
	"urn:schemas-upnp-org:service:ConnectionManager:1",
	"urn:schemas-upnp-org:service:RenderingControl:1",
}

// SSDPServer handles UPnP SSDP discovery on a specific IPv4 interface.
type SSDPServer struct {
	mu       sync.Mutex
	conn     *net.UDPConn
	stopCh   chan struct{}
	ip       string
	port     int
	uuid     string
	location string
}

// NewSSDPServer creates a new SSDPServer instance.
func NewSSDPServer(port int, uuid string) *SSDPServer {
	return &SSDPServer{
		port: port,
		uuid: uuid,
	}
}

// Start begins SSDP multicast listening and periodic NOTIFY announcements on bindIP.
func (s *SSDPServer) Start(bindIP string) error {
	s.Stop()

	s.mu.Lock()
	defer s.mu.Unlock()

	s.ip = bindIP
	s.location = fmt.Sprintf("http://%s:%d/description.xml", bindIP, s.port)

	iface := findInterfaceByIP(bindIP)
	maddr, err := net.ResolveUDPAddr("udp4", ssdpMulticastAddr)
	if err != nil {
		return err
	}

	conn, err := net.ListenMulticastUDP("udp4", iface, maddr)
	if err != nil {
		return fmt.Errorf("listen multicast failed (port 1900 may be occupied by SSDPSRV): %w", err)
	}
	_ = conn.SetReadBuffer(8192)

	s.conn = conn
	s.stopCh = make(chan struct{})

	go s.readLoop(conn, s.stopCh)
	go s.announceLoop(conn, s.stopCh, bindIP)

	log.Printf("[SSDP] Broadcast started on %s", s.location)
	return nil
}

// Stop sends ssdp:byebye and closes the SSDP UDP socket.
func (s *SSDPServer) Stop() {
	s.mu.Lock()
	conn := s.conn
	stopCh := s.stopCh
	ip := s.ip
	s.conn = nil
	s.stopCh = nil
	s.mu.Unlock()

	if stopCh != nil {
		close(stopCh)
	}
	if conn != nil {
		if ip != "" {
			s.sendByebye(conn, ip)
		}
		_ = conn.Close()
	}
}

func (s *SSDPServer) readLoop(conn *net.UDPConn, stopCh chan struct{}) {
	buf := make([]byte, 4096)
	for {
		select {
		case <-stopCh:
			return
		default:
		}
		_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
		n, remoteAddr, err := conn.ReadFromUDP(buf)
		if err != nil {
			if ne, ok := err.(net.Error); ok && ne.Timeout() {
				continue
			}
			return
		}
		msg := string(buf[:n])
		if strings.HasPrefix(msg, "M-SEARCH") {
			s.handleMSearch(conn, remoteAddr, msg)
		}
	}
}

func (s *SSDPServer) handleMSearch(conn *net.UDPConn, remoteAddr *net.UDPAddr, msg string) {
	st := extractHeader(msg, "ST")
	if st == "" {
		return
	}

	var targets []string
	if st == "ssdp:all" {
		targets = append(targets, ssdpUSNs...)
		targets = append(targets, "uuid:"+s.uuid)
	} else {
		for _, usn := range ssdpUSNs {
			if st == usn {
				targets = append(targets, usn)
			}
		}
		if st == "uuid:"+s.uuid {
			targets = append(targets, st)
		}
	}

	for _, target := range targets {
		usn := fmt.Sprintf("uuid:%s::%s", s.uuid, target)
		if target == "uuid:"+s.uuid {
			usn = target
		}
		resp := fmt.Sprintf(
			"HTTP/1.1 200 OK\r\n"+
				"CACHE-CONTROL: max-age=1800\r\n"+
				"DATE: %s\r\n"+
				"EXT:\r\n"+
				"LOCATION: %s\r\n"+
				"SERVER: %s\r\n"+
				"ST: %s\r\n"+
				"USN: %s\r\n"+
				"CONTENT-LENGTH: 0\r\n\r\n",
			time.Now().UTC().Format(time.RFC1123),
			s.location,
			ssdpServerSig,
			target,
			usn,
		)
		_, _ = conn.WriteToUDP([]byte(resp), remoteAddr)
	}
}

func (s *SSDPServer) announceLoop(conn *net.UDPConn, stopCh chan struct{}, bindIP string) {
	s.sendAlive(bindIP)
	ticker := time.NewTicker(30 * time.Second)
	defer ticker.Stop()

	for {
		select {
		case <-stopCh:
			return
		case <-ticker.C:
			s.sendAlive(bindIP)
		}
	}
}

func (s *SSDPServer) sendAlive(bindIP string) {
	laddr, err := net.ResolveUDPAddr("udp4", bindIP+":0")
	if err != nil {
		return
	}
	raddr, err := net.ResolveUDPAddr("udp4", ssdpMulticastAddr)
	if err != nil {
		return
	}
	c, err := net.DialUDP("udp4", laddr, raddr)
	if err != nil {
		return
	}
	defer c.Close()

	allTargets := append([]string{}, ssdpUSNs...)
	allTargets = append(allTargets, "uuid:"+s.uuid)

	for _, nt := range allTargets {
		usn := fmt.Sprintf("uuid:%s::%s", s.uuid, nt)
		if nt == "uuid:"+s.uuid {
			usn = nt
		}
		pkt := fmt.Sprintf(
			"NOTIFY * HTTP/1.1\r\n"+
				"HOST: %s\r\n"+
				"CACHE-CONTROL: max-age=1800\r\n"+
				"LOCATION: %s\r\n"+
				"NT: %s\r\n"+
				"NTS: ssdp:alive\r\n"+
				"SERVER: %s\r\n"+
				"USN: %s\r\n\r\n",
			ssdpMulticastAddr, s.location, nt, ssdpServerSig, usn,
		)
		_, _ = c.Write([]byte(pkt))
	}
}

func (s *SSDPServer) sendByebye(conn *net.UDPConn, bindIP string) {
	laddr, err := net.ResolveUDPAddr("udp4", bindIP+":0")
	if err != nil {
		return
	}
	raddr, err := net.ResolveUDPAddr("udp4", ssdpMulticastAddr)
	if err != nil {
		return
	}
	c, err := net.DialUDP("udp4", laddr, raddr)
	if err != nil {
		return
	}
	defer c.Close()

	allTargets := append([]string{}, ssdpUSNs...)
	allTargets = append(allTargets, "uuid:"+s.uuid)
	for _, nt := range allTargets {
		usn := fmt.Sprintf("uuid:%s::%s", s.uuid, nt)
		if nt == "uuid:"+s.uuid {
			usn = nt
		}
		pkt := fmt.Sprintf(
			"NOTIFY * HTTP/1.1\r\n"+
				"HOST: %s\r\n"+
				"NT: %s\r\n"+
				"NTS: ssdp:byebye\r\n"+
				"USN: %s\r\n\r\n",
			ssdpMulticastAddr, nt, usn,
		)
		_, _ = c.Write([]byte(pkt))
	}
}

func findInterfaceByIP(targetIP string) *net.Interface {
	ifaces, err := net.Interfaces()
	if err != nil {
		return nil
	}
	for i := range ifaces {
		addrs, err := ifaces[i].Addrs()
		if err != nil {
			continue
		}
		for _, addr := range addrs {
			if ipNet, ok := addr.(*net.IPNet); ok && ipNet.IP.To4() != nil {
				if ipNet.IP.String() == targetIP {
					return &ifaces[i]
				}
			}
		}
	}
	return nil
}

func extractHeader(msg, key string) string {
	lines := strings.Split(msg, "\n")
	prefix := strings.ToLower(key) + ":"
	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(strings.ToLower(trimmed), prefix) {
			return strings.TrimSpace(trimmed[len(prefix):])
		}
	}
	return ""
}
