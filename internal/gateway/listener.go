package gateway

import (
	"net"
	"sync"
)

const maxConnections = 256

type limitedListener struct {
	net.Listener
	tokens chan struct{}
}

func (l *limitedListener) Accept() (net.Conn, error) {
	for {
		connection, err := l.Listener.Accept()
		if err != nil {
			return nil, err
		}
		select {
		case l.tokens <- struct{}{}:
			return &limitedConnection{Conn: connection, tokens: l.tokens}, nil
		default:
			_ = connection.Close()
		}
	}
}

type limitedConnection struct {
	net.Conn
	tokens   chan struct{}
	once     sync.Once
	closeErr error
}

func (c *limitedConnection) Close() error {
	c.once.Do(func() {
		c.closeErr = c.Conn.Close()
		<-c.tokens
	})
	return c.closeErr
}
