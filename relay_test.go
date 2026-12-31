package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/smtp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/sesv2"
	smithyhttp "github.com/aws/smithy-go/transport/http"
)

const from = "infisical@example.org"

const second = "alerts@example.org"

const message = "From: \"Infisical\" <infisical@example.org>\r\nTo: bob@example.org\r\nSubject: Hi\r\n\r\nHello\r\n.dot\r\n"

type fakeSES struct {
	mu     sync.Mutex
	inputs []*sesv2.SendEmailInput
	err    error
	delay  time.Duration
}

func (f *fakeSES) SendEmail(_ context.Context, in *sesv2.SendEmailInput, _ ...func(*sesv2.Options)) (*sesv2.SendEmailOutput, error) {
	time.Sleep(f.delay)
	f.mu.Lock()
	defer f.mu.Unlock()
	f.inputs = append(f.inputs, in)
	if f.err != nil {
		return nil, f.err
	}

	return &sesv2.SendEmailOutput{MessageId: aws.String("id-1")}, nil
}

func (f *fakeSES) sent() []*sesv2.SendEmailInput {
	f.mu.Lock()
	defer f.mu.Unlock()

	return f.inputs
}

// serve starts the relay and returns its address and a function that stops it.
func serve(t *testing.T, ses sender) (string, func() error) {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	server := newServer(newRelay(ses, []string{from, second}, ""))
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(func() { _ = server.Close() })

	return listener.Addr().String(), func() error {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()

		return server.Shutdown(ctx)
	}
}

func TestMessageArrivesIntact(t *testing.T) {
	ses := &fakeSES{}
	addr, _ := serve(t, ses)
	if err := smtp.SendMail(addr, nil, from, []string{"bob@example.org", "blind@example.org"}, []byte(message)); err != nil {
		t.Fatal(err)
	}
	in := ses.sent()[0]
	if string(in.Content.Raw.Data) != message || aws.ToString(in.FromEmailAddress) != from {
		t.Errorf("changed: %q", in.Content.Raw.Data)
	}
	if got := in.Destination.ToAddresses; len(got) != 2 || got[1] != "blind@example.org" {
		t.Errorf("recipients: %v", got)
	}
	if in.ConfigurationSetName != nil {
		t.Error("an empty configuration set must not be sent")
	}
}

func TestParallelMessages(t *testing.T) {
	ses := &fakeSES{delay: 20 * time.Millisecond}
	addr, _ := serve(t, ses)
	var wait sync.WaitGroup
	for range 50 {
		wait.Go(func() {
			if err := smtp.SendMail(addr, nil, from, []string{"bob@example.org"}, []byte(message)); err != nil {
				t.Error(err)
			}
		})
	}
	wait.Wait()
	if len(ses.sent()) != 50 {
		t.Errorf("sent %d", len(ses.sent()))
	}
}

func TestEveryListedSenderMaySend(t *testing.T) {
	ses := &fakeSES{}
	addr, _ := serve(t, ses)
	for _, address := range []string{from, second, "Alerts@Example.org"} {
		data := strings.Replace(message, from, address, 1)
		if err := smtp.SendMail(addr, nil, address, []string{"bob@example.org"}, []byte(data)); err != nil {
			t.Errorf("%s: %v", address, err)
		}
	}
	if len(ses.sent()) != 3 {
		t.Errorf("sent %d", len(ses.sent()))
	}
}

func TestConfigurationSet(t *testing.T) {
	ses := &fakeSES{}
	if err := newRelay(ses, []string{from, second}, "set-1").send(from, []string{"bob@example.org"}, []byte(message)); err != nil {
		t.Fatal(err)
	}
	if aws.ToString(ses.sent()[0].ConfigurationSetName) != "set-1" {
		t.Error("configuration set missing")
	}
}

func TestOtherSendersAreRefused(t *testing.T) {
	header := func(value string) string {
		return strings.Replace(message, "\"Infisical\" <infisical@example.org>", value, 1)
	}
	tests := map[string]struct{ envelope, data string }{
		"envelope":          {"mallory@example.org", message},
		"empty envelope":    {"", message},
		"header":            {from, header("mallory@example.org")},
		"display name only": {from, header("\"infisical@example.org\" <mallory@example.org>")},
		"two addresses":     {from, header("infisical@example.org, mallory@example.org")},
		"two headers":       {from, "From: mallory@example.org\r\n" + message},
		"no header":         {from, "Subject: Hi\r\n\r\nHello\r\n"},
		"not a message":     {from, "nonsense"},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			ses := &fakeSES{}
			addr, _ := serve(t, ses)
			err := smtp.SendMail(addr, nil, test.envelope, []string{"bob@example.org"}, []byte(test.data))
			if err == nil || !strings.HasPrefix(err.Error(), "550") || len(ses.sent()) != 0 {
				t.Errorf("got %v after %d calls", err, len(ses.sent()))
			}
		})
	}
}

func TestReplies(t *testing.T) {
	status := func(code int) error {
		return &smithyhttp.ResponseError{
			Response: &smithyhttp.Response{Response: &http.Response{StatusCode: code}},
			Err:      errors.New("secret detail"),
		}
	}
	tests := []struct {
		err    error
		prefix string
	}{
		{status(400), "554"},
		{status(403), "554"},
		{status(429), "451"},
		{status(500), "451"},
		{context.DeadlineExceeded, "451"},
		{errors.New("secret detail"), "451"},
	}
	for _, test := range tests {
		addr, _ := serve(t, &fakeSES{err: test.err})
		err := smtp.SendMail(addr, nil, from, []string{"bob@example.org"}, []byte(message))
		if err == nil || !strings.HasPrefix(err.Error(), test.prefix) || strings.Contains(err.Error(), "secret") {
			t.Errorf("%v: got %v", test.err, err)
		}
	}
}

// converse sends raw bytes and returns everything that the server answers.
func converse(t *testing.T, addr, input string) string {
	t.Helper()
	conn, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	_ = conn.SetDeadline(time.Now().Add(20 * time.Second))
	go func() { _, _ = conn.Write([]byte(input)) }()

	var answers strings.Builder
	for scanner := bufio.NewScanner(conn); scanner.Scan(); {
		answers.WriteString(scanner.Text() + "\n")
	}

	return answers.String()
}

const (
	open     = "EHLO x\r\nMAIL FROM:<" + from + ">\r\nRCPT TO:<bob@example.org>\r\nDATA\r\n"
	smuggled = "MAIL FROM:<" + from + ">\r\nRCPT TO:<smuggled@example.org>\r\nDATA\r\n" + "From: " + from + "\r\n\r\nx\r\n.\r\n"
)

// A body above the limit must not be read as SMTP commands.
func TestOversizedBodyIsNotReadAsCommands(t *testing.T) {
	ses := &fakeSES{}
	addr, _ := serve(t, ses)
	filler := strings.Repeat(strings.Repeat("a", 998)+"\r\n", maxSize/1000+100)
	answers := converse(t, addr, open+"From: "+from+"\r\n\r\n"+filler+smuggled+"QUIT\r\n")
	if len(ses.sent()) != 0 || !strings.Contains(answers, "552") {
		t.Errorf("sent %d, answers:\n%s", len(ses.sent()), answers)
	}
}

// Only CRLF.CRLF may end a message.
func TestBareLineFeedDoesNotEndTheMessage(t *testing.T) {
	for _, end := range []string{"\n.\r\n", "\n.\n", "\r\n.\n", "\r.\r"} {
		ses := &fakeSES{}
		addr, _ := serve(t, ses)
		converse(t, addr, open+"From: "+from+"\r\n\r\na"+end+smuggled+"QUIT\r\n")
		for _, in := range ses.sent() {
			if strings.Contains(strings.Join(in.Destination.ToAddresses, ","), "smuggled") {
				t.Errorf("%q ended the message", end)
			}
		}
	}
}

func TestEndlessLineIsCutOff(t *testing.T) {
	addr, _ := serve(t, &fakeSES{})
	conn, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	_ = conn.SetDeadline(time.Now().Add(10 * time.Second))
	block := []byte(strings.Repeat("a", 1<<20))
	for sent := range 64 {
		if _, err := conn.Write(block); err != nil {
			t.Logf("closed after %d MB", sent)

			return
		}
	}
	t.Error("the server kept reading a 64 MB line")
}

func TestShutdownWaitsForTheMessage(t *testing.T) {
	ses := &fakeSES{delay: 500 * time.Millisecond}
	addr, stop := serve(t, ses)
	result := make(chan error, 1)
	go func() { result <- smtp.SendMail(addr, nil, from, []string{"bob@example.org"}, []byte(message)) }()
	time.Sleep(200 * time.Millisecond)
	if err := stop(); err != nil {
		t.Fatal(err)
	}
	if err := <-result; err != nil || len(ses.sent()) != 1 {
		t.Errorf("client got %v after %d calls", err, len(ses.sent()))
	}
}

func TestSettings(t *testing.T) {
	load := func(values map[string]string) (settings, error) {
		return loadSettings(func(key string) string { return values[key] })
	}
	s, err := load(map[string]string{"SES_RELAY_ALLOW_FROM": "Infisical@Example.org, alerts@example.org"})
	if err != nil || s.addr != defaultAddr || !slices.Equal(s.allowFrom, []string{from, second}) {
		t.Errorf("got %+v, %v", s, err)
	}
	for _, value := range []string{"", "not an address", "a@example.org b@example.org", "@example.org"} {
		if _, err := load(map[string]string{"SES_RELAY_ALLOW_FROM": value}); err == nil {
			t.Error(fmt.Errorf("%q must be refused", value))
		}
	}
}
