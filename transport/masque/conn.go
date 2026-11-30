package masque

import (
	"context"
	go_errors "errors"
	"net/netip"
	"slices"
	"sync"
	"time"

	"github.com/sagernet/quic-go"
	"github.com/sagernet/quic-go/http3"
	"github.com/sagernet/sing-box/transport/masque/connectip"
	"github.com/sagernet/sing/common/logger"
	"net"
)

type PacketTooBigError struct {
	ICMP []byte
}

func (e *PacketTooBigError) Error() string {
	return "packet too big for the tunnel"
}

type httpConn interface {
	LocalAddr() net.Addr
	RemoteAddr() net.Addr
	Close() error
}

type quicConn struct {
	*quic.Conn
	transport *http3.Transport
}

func (c quicConn) Close() error {
	err := c.CloseWithError(quic.ApplicationErrorCode(http3.ErrCodeNoError), "")
	if c.transport != nil {
		_ = c.transport.Close()
	}
	return err
}

type Conn struct {
	ipConn    *connectip.Conn
	httpConn  httpConn
	local     []netip.Addr
	logger    logger.Logger
	closeOnce sync.Once
}

func (c *Conn) LocalAddrs() []netip.Addr {
	return c.local
}

func (c *Conn) Read(b []byte) (int, error) {
	return c.ipConn.ReadPacket(b)
}

func (c *Conn) Write(b []byte) (int, error) {
	icmp, err := c.ipConn.WritePacket(b)
	if err != nil {
		if go_errors.Is(err, connectip.ErrMTUTooSmall) {
			c.logger.Warn("MASQUE: closing the tunnel as it cannot carry ", MinPacketSize, "-byte packets")
		} else {
			c.logger.Info("MASQUE: closing the tunnel as sending failed: ", err)
		}
		c.Close()
		return 0, err
	}
	if len(icmp) > 0 {
		return 0, &PacketTooBigError{ICMP: icmp}
	}
	return len(b), nil
}

func (c *Conn) Close() error {
	c.closeOnce.Do(func() {
		c.ipConn.Close()
		c.httpConn.Close()
	})
	return nil
}

func (c *Conn) LocalAddr() net.Addr {
	return c.httpConn.LocalAddr()
}

func (c *Conn) RemoteAddr() net.Addr {
	return c.httpConn.RemoteAddr()
}

func (c *Conn) SetDeadline(time.Time) error {
	return nil
}

func (c *Conn) SetReadDeadline(time.Time) error {
	return nil
}

func (c *Conn) SetWriteDeadline(time.Time) error {
	return nil
}

func (c *Conn) serveAddressAssignments() {
	for {
		assigned, err := c.ipConn.ReceiveAddressAssignment(context.Background())
		if err != nil {
			return
		}
		for _, addr := range c.local {
			if !slices.ContainsFunc(assigned, func(a connectip.AssignedAddress) bool { return !a.Rejected() && a.IPPrefix.Contains(addr) }) {
				c.logger.Info("MASQUE: closing the tunnel as the proxy withdrew ", addr)
				c.Close()
				return
			}
		}
		if len(localAddrs(assigned)) > len(c.local) {
			c.logger.Info("MASQUE: the proxy assigned another IP family, which is used once the tunnel is set up again")
		}
	}
}

func (c *Conn) serveAddressRequests() {
	for {
		req, err := c.ipConn.ReceiveAddressRequest(context.Background())
		if err != nil {
			return
		}
		if err := req.Respond(make([]netip.Prefix, len(req.Prefixes)), nil); err != nil {
			return
		}
	}
}
