package chatwoot

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/erasure/erasureserver"
)

// maxErasurePages bounds one listing, should Chatwoot repeat a page for ever.
const maxErasurePages = 400

// EraseTenant deletes an account's contacts and conversations. Chatwoot deletes
// in the background, so the result is complete only once it lists neither.
func (c *Client) EraseTenant(ctx context.Context, request erasureserver.OutsideRequest) (erasureserver.OutsideResult, error) {
	var result erasureserver.OutsideResult
	conversations, err := c.allTenantConversations(ctx, request.TenantID)
	if errors.Is(err, ErrTenantAttributeUndefined) {
		result.Unconfirmed = append(result.Unconfirmed, "conversations that support staff started under another contact, because Chatwoot does not define the tenant_id conversation attribute")
	} else if err != nil {
		return result, err
	}
	for _, id := range conversations {
		if _, err = c.deleteObject(ctx, fmt.Sprintf("conversations/%d", id)); err != nil {
			return result, err
		}
	}
	if len(conversations) > 0 {
		result.Deleted += int64(len(conversations))
		result.Waiting = append(result.Waiting, fmt.Sprintf("conversations that Chatwoot is deleting: %d", len(conversations)))
	}

	contacts, foreign := map[int64]bool{}, 0
	for _, text := range append([]string{request.TenantID}, request.Emails...) {
		found, searchErr := c.searchContacts(ctx, text)
		if searchErr != nil {
			return result, searchErr
		}
		for _, contact := range found {
			switch {
			case contact.Identifier == request.TenantID, contact.Identifier == "" && strings.EqualFold(contact.Email, text):
				contacts[contact.ID] = true
			case strings.EqualFold(contact.Email, text):
				foreign++
			}
		}
	}
	if foreign > 0 {
		result.Unconfirmed = append(result.Unconfirmed, fmt.Sprintf("contacts of other accounts that have an address of this one: %d", foreign))
	}
	online := 0
	for id := range contacts {
		status, deleteErr := c.deleteObject(ctx, fmt.Sprintf("contacts/%d", id))
		if deleteErr != nil {
			return result, deleteErr
		}
		if status == http.StatusUnprocessableEntity {
			online++
			continue
		}
		result.Deleted++
	}
	if online > 0 {
		result.Waiting = append(result.Waiting, "Chatwoot deletes a contact only while it is not online")
	}
	if len(contacts) > online {
		result.Waiting = append(result.Waiting, fmt.Sprintf("contacts that Chatwoot is deleting: %d", len(contacts)-online))
	}
	return result, nil
}

func (c *Client) allTenantConversations(ctx context.Context, tenantID string) ([]int64, error) {
	var ids []int64
	seen := map[int64]bool{}
	for page := 1; page <= maxErasurePages; page++ {
		conversations, err := c.ListTenantConversations(ctx, tenantID, page)
		if err != nil {
			return nil, err
		}
		added := false
		for _, conversation := range conversations {
			if conversation.CustomAttributes["tenant_id"] == tenantID && !seen[conversation.ID] {
				seen[conversation.ID], added = true, true
				ids = append(ids, conversation.ID)
			}
		}
		if !added {
			break
		}
	}
	return ids, nil
}

// searchContacts returns every contact whose name, address, phone number or
// identifier contains the text.
func (c *Client) searchContacts(ctx context.Context, text string) ([]Contact, error) {
	var contacts []Contact
	seen := map[int64]bool{}
	for page := 1; page <= maxErasurePages; page++ {
		endpoint := fmt.Sprintf("%s/api/v1/accounts/%d/contacts/search?q=%s&page=%d", c.baseURL, c.accountID, url.QueryEscape(text), page)
		resp, err := c.doRequest(ctx, http.MethodGet, endpoint, nil)
		if err != nil {
			return nil, searchError(err)
		}
		var result contactListEnvelope
		decodeErr := json.NewDecoder(resp.Body).Decode(&result)
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			return nil, fmt.Errorf("search contacts: status %d", resp.StatusCode)
		}
		if decodeErr != nil {
			return nil, fmt.Errorf("decode contacts: %w", decodeErr)
		}
		added := false
		for _, contact := range result.Payload {
			if !seen[contact.ID] {
				seen[contact.ID], added = true, true
				contacts = append(contacts, contact)
			}
		}
		if !added {
			break
		}
	}
	return contacts, nil
}

// searchError drops the address of the request, which contains the search text.
func searchError(err error) error {
	var failed *url.Error
	if errors.As(err, &failed) {
		err = failed.Err
	}
	return fmt.Errorf("search contacts: %w", err)
}

// deleteObject deletes one object of the Chatwoot account. One that is gone
// counts as deleted. Chatwoot refuses with 422 to delete a contact that is
// online, and the caller gets that status.
func (c *Client) deleteObject(ctx context.Context, path string) (int, error) {
	resp, err := c.doRequest(ctx, http.MethodDelete, fmt.Sprintf("%s/api/v1/accounts/%d/%s", c.baseURL, c.accountID, path), nil)
	if err != nil {
		return 0, fmt.Errorf("delete: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	switch {
	case resp.StatusCode >= 200 && resp.StatusCode < 300, resp.StatusCode == http.StatusNotFound:
		return resp.StatusCode, nil
	case resp.StatusCode == http.StatusUnprocessableEntity && strings.HasPrefix(path, "contacts/"):
		return resp.StatusCode, nil
	}
	return resp.StatusCode, fmt.Errorf("delete %s: status %d", path, resp.StatusCode)
}
