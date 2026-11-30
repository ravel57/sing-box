package trusttunnel

import (
	"context"
	"net"
	"net/netip"
	"os"
	"sync"
	"time"

	E "github.com/sagernet/sing/common/exceptions"
	M "github.com/sagernet/sing/common/metadata"
	"github.com/sagernet/sing/common/pipe"
)

// The tunnel source address is local to the stream; the server only echoes it back as the
// reply destination, so the port alone identifies a packet conn.
var tunnelSourceAddr = netip.MustParseAddr("198.18.0.1")

const udpQueueSize = 128

type udpMux struct {
	open    func(ctx context.Context) (net.Conn, error)
	resolve func(ctx context.Context, domain string) ([]netip.Addr, error)

	openAccess sync.Mutex
	access     sync.Mutex
	session    *udpSession
	nextID     uint16
	closed     bool
}

type udpSession struct {
	conn       net.Conn
	writeLock  sync.Mutex
	conns      map[uint16]*udpConn
	closed     bool
	closeCause error
}

func (m *udpMux) ensureSession(ctx context.Context) (*udpSession, error) {
	m.access.Lock()
	if m.closed {
		m.access.Unlock()
		return nil, net.ErrClosed
	}
	if m.session != nil && !m.session.closed {
		session := m.session
		m.access.Unlock()
		return session, nil
	}
	m.access.Unlock()

	m.openAccess.Lock()
	defer m.openAccess.Unlock()

	m.access.Lock()
	if m.closed {
		m.access.Unlock()
		return nil, net.ErrClosed
	}
	if m.session != nil && !m.session.closed {
		session := m.session
		m.access.Unlock()
		return session, nil
	}
	m.access.Unlock()

	conn, err := m.open(ctx)
	if err != nil {
		return nil, err
	}

	m.access.Lock()
	if m.closed {
		m.access.Unlock()
		conn.Close()
		return nil, net.ErrClosed
	}
	session := &udpSession{conn: conn, conns: make(map[uint16]*udpConn)}
	m.session = session
	m.access.Unlock()
	go m.readLoop(session)
	return session, nil
}

func (m *udpMux) listen(ctx context.Context) (*udpConn, error) {
	session, err := m.ensureSession(ctx)
	if err != nil {
		return nil, err
	}
	m.access.Lock()
	defer m.access.Unlock()
	if m.closed || session.closed {
		return nil, net.ErrClosed
	}
	var port uint16
	for range 1 << 16 {
		m.nextID++
		if m.nextID < 1024 {
			m.nextID = 1024
		}
		if session.conns[m.nextID] == nil {
			port = m.nextID
			break
		}
	}
	if port == 0 {
		return nil, E.New("too many UDP associations")
	}
	conn := &udpConn{
		mux:          m,
		session:      session,
		source:       netip.AddrPortFrom(tunnelSourceAddr, port),
		queue:        make(chan udpFrame, udpQueueSize),
		done:         make(chan struct{}),
		readDeadline: pipe.MakeDeadline(),
	}
	session.conns[port] = conn
	return conn, nil
}

func (m *udpMux) Close() error {
	m.access.Lock()
	m.closed = true
	session := m.session
	m.session = nil
	m.access.Unlock()
	if session != nil {
		m.closeSession(session, net.ErrClosed)
	}
	return nil
}

func (m *udpMux) readLoop(session *udpSession) {
	for {
		frame, err := readServerFrame(session.conn)
		if err != nil {
			m.closeSession(session, err)
			return
		}
		m.access.Lock()
		conn := session.conns[frame.destination.Port()]
		m.access.Unlock()
		if conn == nil {
			continue
		}
		select {
		case conn.queue <- frame:
		default:
		}
	}
}

func (m *udpMux) closeSession(session *udpSession, cause error) {
	m.access.Lock()
	if session.closed {
		m.access.Unlock()
		return
	}
	session.closed = true
	session.closeCause = cause
	conns := session.conns
	session.conns = nil
	m.access.Unlock()
	session.conn.Close()
	for _, conn := range conns {
		conn.closeWithError(cause)
	}
}

func (m *udpMux) remove(session *udpSession, port uint16) {
	m.access.Lock()
	defer m.access.Unlock()
	delete(session.conns, port)
}

type udpConn struct {
	mux     *udpMux
	session *udpSession
	source  netip.AddrPort
	queue   chan udpFrame

	done         chan struct{}
	closeOnce    sync.Once
	closeCause   error
	readDeadline pipe.Deadline
	writeAccess  sync.Mutex
	writeBuffer  []byte
}

func (c *udpConn) closeWithError(cause error) {
	c.closeOnce.Do(func() {
		c.closeCause = cause
		close(c.done)
	})
}

func (c *udpConn) Close() error {
	c.closeWithError(net.ErrClosed)
	c.mux.remove(c.session, c.source.Port())
	return nil
}

func (c *udpConn) ReadFrom(p []byte) (int, net.Addr, error) {
	select {
	case frame := <-c.queue:
		n := copy(p, frame.payload)
		return n, net.UDPAddrFromAddrPort(frame.source), nil
	case <-c.done:
		return 0, nil, c.closeCause
	case <-c.readDeadline.Wait():
		return 0, nil, os.ErrDeadlineExceeded
	}
}

func (c *udpConn) WriteTo(p []byte, addr net.Addr) (int, error) {
	select {
	case <-c.done:
		return 0, c.closeCause
	default:
	}
	if len(p) > maxUDPPayload {
		return 0, E.New("UDP payload too large: ", len(p))
	}
	destination, err := c.resolveDestination(M.SocksaddrFromNet(addr))
	if err != nil {
		return 0, err
	}
	c.writeAccess.Lock()
	c.writeBuffer = appendClientFrame(c.writeBuffer[:0], udpFrame{source: c.source, destination: destination, payload: p}, "")
	c.session.writeLock.Lock()
	_, err = c.session.conn.Write(c.writeBuffer)
	c.session.writeLock.Unlock()
	c.writeAccess.Unlock()
	if err != nil {
		c.mux.closeSession(c.session, err)
		return 0, err
	}
	return len(p), nil
}

func (c *udpConn) resolveDestination(destination M.Socksaddr) (netip.AddrPort, error) {
	if destination.IsFqdn() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		go func() {
			select {
			case <-c.done:
				cancel()
			case <-ctx.Done():
			}
		}()
		addresses, err := c.mux.resolve(ctx, destination.Fqdn)
		if err != nil {
			return netip.AddrPort{}, E.Cause(err, "resolve ", destination.Fqdn)
		}
		if len(addresses) == 0 {
			return netip.AddrPort{}, E.New("no address found for ", destination.Fqdn)
		}
		return netip.AddrPortFrom(addresses[0], destination.Port), nil
	}
	return destination.AddrPort(), nil
}

func (c *udpConn) LocalAddr() net.Addr { return net.UDPAddrFromAddrPort(c.source) }

func (c *udpConn) SetDeadline(t time.Time) error {
	return c.SetReadDeadline(t)
}

func (c *udpConn) SetReadDeadline(t time.Time) error {
	c.readDeadline.Set(t)
	return nil
}

func (c *udpConn) SetWriteDeadline(time.Time) error { return nil }
