package cost

import (
	"bufio"
	"context"
	"net"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// fakeSMTP is a plain-text SMTP server on 127.0.0.1 that keeps the DATA of
// each message it accepts.
type fakeSMTP struct {
	ln   net.Listener
	mu   sync.Mutex
	msgs []string
	wg   sync.WaitGroup
}

func newFakeSMTP(t *testing.T) *fakeSMTP {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	s := &fakeSMTP{ln: ln}
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			s.serve(c)
		}
	}()
	t.Cleanup(func() {
		_ = ln.Close()
		s.wg.Wait()
	})
	return s
}

func (s *fakeSMTP) port() int { return s.ln.Addr().(*net.TCPAddr).Port }

func (s *fakeSMTP) serve(c net.Conn) {
	defer func() { _ = c.Close() }()
	_ = c.SetDeadline(time.Now().Add(10 * time.Second))
	r := bufio.NewReader(c)
	say := func(line string) { _, _ = c.Write([]byte(line + "\r\n")) }
	say("220 localhost ESMTP")
	for {
		line, err := r.ReadString('\n')
		if err != nil {
			return
		}
		switch cmd := strings.ToUpper(strings.TrimSpace(line)); {
		case strings.HasPrefix(cmd, "EHLO"), strings.HasPrefix(cmd, "HELO"):
			say("250 localhost")
		case strings.HasPrefix(cmd, "DATA"):
			say("354 go ahead")
			var data strings.Builder
			for {
				l, err := r.ReadString('\n')
				if err != nil {
					return
				}
				if l == ".\r\n" {
					break
				}
				data.WriteString(l)
			}
			s.mu.Lock()
			s.msgs = append(s.msgs, data.String())
			s.mu.Unlock()
			say("250 ok")
		case strings.HasPrefix(cmd, "QUIT"):
			say("221 bye")
			return
		default: // MAIL, RCPT, RSET, NOOP
			say("250 ok")
		}
	}
}

func (s *fakeSMTP) messages() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.msgs...)
}

// TestEmailAlert_AProjectIDCantInjectAHeader pins #2305. A fleet alert's
// ProjectID is a writer id taken from an S3 key (path.Base of a listing's
// CommonPrefix), which nothing sanitized. It went into the email's Subject:
// header as it was, so a key such as writers/w1<LF>Bcc: …/ added a header to
// the alert email: net/smtp turns the bare LF into CRLF.
func TestEmailAlert_AProjectIDCantInjectAHeader(t *testing.T) {
	srv := newFakeSMTP(t)
	n := NewBudgetAlertNotifier(&BudgetAlertConfig{
		Enabled:           true,
		CooldownPeriod:    time.Hour,
		EmailEnabled:      true,
		EmailRecipients:   []string{"ops@example.invalid"},
		SMTPHost:          "127.0.0.1",
		SMTPPort:          srv.port(),
		SMTPFrom:          "cargoship@example.invalid",
		SendProjectAlerts: true,
		SendGlobalAlerts:  true,
	}, aws.Config{})
	id := "w1\nBcc: someone@example.invalid\r\nX-Injected: yes\x1b]0;x\x07"
	require.NoError(t, n.SendAlert(context.Background(), &BudgetAlert{
		ID: "a", Timestamp: time.Now(), Type: AlertTypeStaleWriter, Severity: SeverityCritical,
		ProjectID: id, Description: "writer " + strconv.Quote(id) + " is stale",
	}))

	msgs := srv.messages()
	require.Len(t, msgs, 1)
	header, body, ok := strings.Cut(msgs[0], "\r\n\r\n")
	require.True(t, ok, "no blank line ends the header:\n%q", msgs[0])
	lines := strings.Split(header, "\r\n")
	require.Len(t, lines, 3, "the header is From, To and Subject only:\n%q", header)
	assert.True(t, strings.HasPrefix(lines[2], "Subject: "), "%q", lines[2])
	assert.Contains(t, lines[2], "Project: w1 Bcc: someone@example.invalid  X-Injected: yes]0;x")
	assert.NotContains(t, header, "\x1b")
	for _, l := range strings.Split(body, "\r\n") {
		assert.False(t, strings.HasPrefix(l, "Bcc:") || strings.HasPrefix(l, "X-Injected:"),
			"the body has a line from the project id: %q", l)
	}
}
