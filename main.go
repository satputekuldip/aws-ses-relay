// Command aws-ses-relay accepts mail over SMTP on a local address and sends it
// through the Amazon SES v2 API with the credentials of an IAM role. It is for
// apps that only speak SMTP: SES's own SMTP endpoint does not accept role
// credentials.
//
// There is no login and no TLS on the SMTP side, so only the app may be able to
// reach it: listen on 127.0.0.1 or on a network that the two have to themselves.
package main

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/mail"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/sesv2"
	"github.com/emersion/go-smtp"
)

const (
	defaultAddr = "127.0.0.1:1025"
	// SES accepts at most 50 recipients per message.
	maxRecipients = 50
	maxSize       = 10 << 20
	maxLineLength = 16 << 10
	idleTimeout   = 30 * time.Second
	// Longer than sendTimeout, so that a message being sent can finish.
	shutdownTimeout = 15 * time.Second
)

// settings come from the environment only.
type settings struct {
	addr      string
	allowFrom []string
	configSet string
}

func loadSettings(getenv func(string) string) (settings, error) {
	s := settings{
		addr:      getenv("SES_RELAY_ADDR"),
		configSet: getenv("SES_RELAY_CONFIG_SET"),
	}
	if s.addr == "" {
		s.addr = defaultAddr
	}

	from, err := mail.ParseAddressList(getenv("SES_RELAY_ALLOW_FROM"))
	if err != nil {
		return settings{}, fmt.Errorf("SES_RELAY_ALLOW_FROM must list the addresses that may send, separated by commas: %w", err)
	}
	for _, address := range from {
		s.allowFrom = append(s.allowFrom, strings.ToLower(address.Address))
	}

	return s, nil
}

func newServer(r *relay) *smtp.Server {
	server := smtp.NewServer(smtp.BackendFunc(func(*smtp.Conn) (smtp.Session, error) {
		return &session{relay: r}, nil
	}))
	server.Domain = "aws-ses-relay"
	server.MaxMessageBytes = maxSize
	server.MaxRecipients = maxRecipients
	server.MaxLineLength = maxLineLength
	server.ReadTimeout = idleTimeout
	server.WriteTimeout = idleTimeout

	return server
}

func run() error {
	s, err := loadSettings(os.Getenv)
	if err != nil {
		return err
	}

	aws, err := config.LoadDefaultConfig(context.Background())
	if err != nil {
		return fmt.Errorf("aws config: %w", err)
	}
	if aws.Region == "" {
		return errors.New("aws config: set AWS_REGION")
	}

	listener, err := net.Listen("tcp", s.addr)
	if err != nil {
		return err
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	server := newServer(newRelay(sesv2.NewFromConfig(aws), s.allowFrom, s.configSet))
	served := make(chan error, 1)
	go func() { served <- server.Serve(listener) }()
	fmt.Printf("listening on %s, sending as %s\n", listener.Addr(), strings.Join(s.allowFrom, ", "))

	select {
	case err := <-served:
		return err
	case <-ctx.Done():
		drain, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
		defer cancel()

		// Only idle clients can still be connected after the timeout.
		if err := server.Shutdown(drain); !errors.Is(err, context.DeadlineExceeded) {
			return err
		}

		return server.Close()
	}
}

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
