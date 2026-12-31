package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/mail"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/sesv2"
	"github.com/aws/aws-sdk-go-v2/service/sesv2/types"
	smithyhttp "github.com/aws/smithy-go/transport/http"
	"github.com/emersion/go-smtp"
)

// sendTimeout bounds one message, including the SDK's own retries.
const sendTimeout = 10 * time.Second

var errDeniedSender = &smtp.SMTPError{Code: 550, EnhancedCode: smtp.EnhancedCode{5, 7, 1}, Message: "Sender not allowed"}

// sender is the part of the SES client that the relay uses.
type sender interface {
	SendEmail(context.Context, *sesv2.SendEmailInput, ...func(*sesv2.Options)) (*sesv2.SendEmailOutput, error)
}

type relay struct {
	ses       sender
	allowFrom []string // in lower case
	configSet *string
}

func newRelay(ses sender, allowFrom []string, configSet string) *relay {
	r := &relay{ses: ses, allowFrom: allowFrom}
	if configSet != "" {
		r.configSet = aws.String(configSet)
	}

	return r
}

// send passes one message to SES and returns the SMTP error for the client.
func (r *relay) send(from string, to []string, data []byte) error {
	if !r.allowed(from, data) {
		logResult(len(to), len(data), "", errDeniedSender)

		return errDeniedSender
	}

	ctx, cancel := context.WithTimeout(context.Background(), sendTimeout)
	defer cancel()

	// The recipients come from the SMTP envelope, which includes blind copies.
	out, err := r.ses.SendEmail(ctx, &sesv2.SendEmailInput{
		ConfigurationSetName: r.configSet,
		FromEmailAddress:     aws.String(from),
		Destination:          &types.Destination{ToAddresses: to},
		Content:              &types.EmailContent{Raw: &types.RawMessage{Data: data}},
	})
	if err != nil {
		logResult(len(to), len(data), "", err)

		return replyFor(err)
	}
	logResult(len(to), len(data), aws.ToString(out.MessageId), nil)

	return nil
}

// replyFor turns an SES error into an SMTP reply: 5xx when a retry cannot help,
// 4xx otherwise. The details are only in the log.
func replyFor(err error) error {
	var response *smithyhttp.ResponseError
	if errors.As(err, &response) {
		status := response.HTTPStatusCode()
		if status >= 400 && status < 500 && status != 429 {
			return &smtp.SMTPError{Code: 554, EnhancedCode: smtp.EnhancedCode{5, 3, 0}, Message: "SES refused the message"}
		}
	}

	return &smtp.SMTPError{Code: 451, EnhancedCode: smtp.EnhancedCode{4, 3, 0}, Message: "SES is not available, try again later"}
}

// mayUse reports whether the address is on the list.
func (r *relay) mayUse(address string) bool {
	return slices.Contains(r.allowFrom, strings.ToLower(address))
}

// allowed reports whether both the envelope and the From header name an
// allowed sender. The recipient sees the header, so the envelope is not enough.
func (r *relay) allowed(from string, data []byte) bool {
	if !r.mayUse(from) {
		return false
	}

	message, err := mail.ReadMessage(bytes.NewReader(data))
	if err != nil || len(message.Header["From"]) != 1 {
		return false
	}
	header, err := message.Header.AddressList("From")

	return err == nil && len(header) == 1 && r.mayUse(header[0].Address)
}

// logResult writes one JSON line. It leaves out recipients and content.
func logResult(recipients, size int, id string, err error) {
	entry := struct {
		Time       time.Time `json:"time"`
		Recipients int       `json:"recipients"`
		Bytes      int       `json:"bytes"`
		MessageID  string    `json:"message_id,omitempty"`
		Error      string    `json:"error,omitempty"`
	}{Time: time.Now().UTC(), Recipients: recipients, Bytes: size, MessageID: id}
	if err != nil {
		entry.Error = err.Error()
	}

	_ = json.NewEncoder(os.Stdout).Encode(entry)
}

// session is one SMTP connection.
type session struct {
	relay *relay
	from  string
	to    []string
}

func (s *session) Mail(from string, _ *smtp.MailOptions) error {
	if !s.relay.mayUse(from) {
		return errDeniedSender
	}
	s.from = from

	return nil
}

func (s *session) Rcpt(to string, _ *smtp.RcptOptions) error {
	s.to = append(s.to, to)

	return nil
}

func (s *session) Data(r io.Reader) error {
	data, err := io.ReadAll(r)
	if err != nil {
		return err
	}

	return s.relay.send(s.from, s.to, data)
}

func (s *session) Reset() { s.from, s.to = "", nil }

func (s *session) Logout() error { return nil }
