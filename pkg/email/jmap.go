package email

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"
)

const (
	jmapCore = "urn:ietf:params:jmap:core"
	jmapMail = "urn:ietf:params:jmap:mail"
	// jmapPage is below the 500 objects that every JMAP server should accept.
	jmapPage        = 100
	jmapAnswerLimit = 8 << 20
)

// Mailbox deletes sent mail at a provider that offers JMAP (RFC 8620 and 8621).
// SMTP can send mail but not delete it.
type Mailbox struct {
	sessionURL string
	token      string
	client     *http.Client
}

// NewMailbox uses the JMAP session at sessionURL with a bearer token.
func NewMailbox(sessionURL, token string) (*Mailbox, error) {
	parsed, err := url.Parse(sessionURL)
	if err != nil || parsed.Host == "" || parsed.Scheme != "https" || token == "" {
		return nil, errors.New("a JMAP mailbox needs an https session address and a token")
	}
	return &Mailbox{sessionURL: sessionURL, token: token, client: &http.Client{Timeout: 30 * time.Second}}, nil
}

type jmapAddress struct {
	Email string `json:"email"`
}

type jmapMessage struct {
	ID      string        `json:"id"`
	From    []jmapAddress `json:"from"`
	To      []jmapAddress `json:"to"`
	ReplyTo []jmapAddress `json:"replyTo"`
}

// DeleteSent deletes the messages that the platform sent to an address, or on
// behalf of it with a reply address. fromDomain is the platform's sender domain;
// other mail in the mailbox stays. Repeating the call is safe.
func (m *Mailbox) DeleteSent(ctx context.Context, fromDomain, address string) (int64, error) {
	deleted, err := m.deleteSent(ctx, fromDomain, address)
	return deleted, RedactAddressInError(err, address)
}

func (m *Mailbox) deleteSent(ctx context.Context, fromDomain, address string) (int64, error) {
	if fromDomain == "" || address == "" {
		return 0, errors.New("deleting mail needs a sender domain and an address")
	}
	api, account, err := m.session(ctx)
	if err != nil {
		return 0, err
	}
	var deleted int64
	for position := 0; ; {
		var found struct {
			IDs []string `json:"ids"`
		}
		filter := map[string]any{"operator": "OR", "conditions": []any{
			map[string]any{"to": address}, map[string]any{"header": []string{"Reply-To", address}},
		}}
		if err = m.call(ctx, api, "Email/query", map[string]any{
			"accountId": account, "filter": filter, "sort": []any{map[string]any{"property": "receivedAt"}}, "position": position, "limit": jmapPage,
		}, &found); err != nil {
			return deleted, err
		}
		if len(found.IDs) == 0 {
			return deleted, nil
		}
		var messages struct {
			List []jmapMessage `json:"list"`
		}
		if err = m.call(ctx, api, "Email/get", map[string]any{
			"accountId": account, "ids": found.IDs, "properties": []string{"id", "from", "to", "replyTo"},
		}, &messages); err != nil {
			return deleted, err
		}
		// The server's search matches parts of a name or an address too.
		var own []string
		for _, message := range messages.List {
			if sentBy(message.From, fromDomain) && (hasAddress(message.To, address) || hasAddress(message.ReplyTo, address)) {
				own = append(own, message.ID)
			}
		}
		if len(own) > 0 {
			removed, destroyErr := m.destroy(ctx, api, account, own)
			deleted += removed
			if destroyErr != nil {
				return deleted, destroyErr
			}
		}
		position += len(found.IDs) - len(own)
	}
}

func sentBy(from []jmapAddress, domain string) bool {
	return len(from) > 0 && !slices.ContainsFunc(from, func(a jmapAddress) bool {
		_, host, _ := strings.Cut(a.Email, "@")
		return !strings.EqualFold(host, domain)
	})
}

func hasAddress(addresses []jmapAddress, address string) bool {
	return slices.ContainsFunc(addresses, func(a jmapAddress) bool { return strings.EqualFold(a.Email, address) })
}

// destroy deletes messages for good. One that is already gone counts as deleted.
func (m *Mailbox) destroy(ctx context.Context, api, account string, ids []string) (int64, error) {
	var answer struct {
		Destroyed    []string `json:"destroyed"`
		NotDestroyed map[string]struct {
			Type string `json:"type"`
		} `json:"notDestroyed"`
	}
	if err := m.call(ctx, api, "Email/set", map[string]any{"accountId": account, "destroy": ids}, &answer); err != nil {
		return 0, err
	}
	for _, id := range ids {
		if slices.Contains(answer.Destroyed, id) {
			continue
		}
		if reason := answer.NotDestroyed[id].Type; reason != "notFound" {
			return int64(len(answer.Destroyed)), fmt.Errorf("the mail provider did not delete a message: %q", reason)
		}
	}
	return int64(len(answer.Destroyed)), nil
}

// session returns the address of the API and the mail account of the token.
func (m *Mailbox) session(ctx context.Context) (api, account string, err error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, m.sessionURL, nil)
	if err != nil {
		return "", "", err
	}
	var session struct {
		APIURL          string            `json:"apiUrl"`
		PrimaryAccounts map[string]string `json:"primaryAccounts"`
	}
	if err = m.send(req, &session); err != nil {
		return "", "", fmt.Errorf("read the JMAP session: %w", err)
	}
	base, err := url.Parse(m.sessionURL)
	if err != nil {
		return "", "", err
	}
	target, err := base.Parse(session.APIURL)
	if err != nil || session.APIURL == "" || target.Scheme != base.Scheme || session.PrimaryAccounts[jmapMail] == "" {
		return "", "", errors.New("the JMAP session names no usable mail account")
	}
	return target.String(), session.PrimaryAccounts[jmapMail], nil
}

func (m *Mailbox) call(ctx context.Context, api, method string, arguments, out any) error {
	body, err := json.Marshal(map[string]any{"using": []string{jmapCore, jmapMail}, "methodCalls": []any{[]any{method, arguments, "0"}}})
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, api, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	var answer struct {
		MethodResponses [][]json.RawMessage `json:"methodResponses"`
	}
	if err = m.send(req, &answer); err != nil {
		return fmt.Errorf("%s: %w", method, err)
	}
	if len(answer.MethodResponses) != 1 || len(answer.MethodResponses[0]) != 3 {
		return fmt.Errorf("%s: unexpected answer", method)
	}
	var name string
	if err = json.Unmarshal(answer.MethodResponses[0][0], &name); err != nil {
		return fmt.Errorf("%s: %w", method, err)
	}
	if name != method {
		var failure struct {
			Type string `json:"type"`
		}
		_ = json.Unmarshal(answer.MethodResponses[0][1], &failure) //nolint:errcheck // the type only explains the failure
		return fmt.Errorf("%s: the mail provider answered %s %q", method, name, failure.Type)
	}
	return json.Unmarshal(answer.MethodResponses[0][1], out)
}

func (m *Mailbox) send(req *http.Request, out any) error {
	req.Header.Set("Authorization", "Bearer "+m.token)
	req.Header.Set("Accept", "application/json")
	resp, err := m.client.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("status %d", resp.StatusCode)
	}
	return json.NewDecoder(io.LimitReader(resp.Body, jmapAnswerLimit)).Decode(out)
}
