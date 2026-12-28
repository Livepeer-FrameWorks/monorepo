package mollie

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
)

// EraseCustomer cancels the customer's subscriptions, revokes its mandates and
// deletes the customer. It reports false when Mollie no longer had it. Mollie
// keeps the payments.
func (c *Client) EraseCustomer(ctx context.Context, id string) (bool, error) {
	path := "v2/customers/" + url.PathEscape(id)
	for _, kind := range []string{"subscriptions", "mandates"} {
		ids, err := c.openCustomerObjects(ctx, path, kind)
		if objectGone(err) {
			return false, nil
		}
		if err != nil {
			return false, fmt.Errorf("list %s of Mollie customer %s: %w", kind, id, err)
		}
		for _, object := range ids {
			if err = c.deleteObject(ctx, path+"/"+kind+"/"+url.PathEscape(object)); err == nil || objectGone(err) {
				continue
			}
			// Mollie answers 422 when the subscription ended meanwhile.
			if live, liveErr := c.HasLiveSubscription(ctx, id, object); kind == "subscriptions" && liveErr == nil && !live {
				continue
			}
			return false, fmt.Errorf("end %s of Mollie customer %s: %w", kind, id, err)
		}
	}
	err := c.deleteObject(ctx, path)
	if objectGone(err) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("delete Mollie customer %s: %w", id, err)
	}
	return true, nil
}

// objectGone reports that Mollie does not know the object, or knows that it was
// deleted earlier.
func objectGone(err error) bool {
	var providerErr *APIError
	return errors.As(err, &providerErr) && (providerErr.StatusCode == http.StatusNotFound || providerErr.StatusCode == http.StatusGone)
}

// openCustomerObjects lists the customer's subscriptions that still charge, or
// its mandates.
func (c *Client) openCustomerObjects(ctx context.Context, customerPath, kind string) ([]string, error) {
	first, err := c.mollieURL(customerPath + "/" + kind + "?limit=250")
	if err != nil {
		return nil, err
	}
	var ids []string
	seen := map[string]bool{}
	for next := first.String(); next != ""; {
		// The next page comes from the answer, and the request carries the API key.
		page, parseErr := url.Parse(next)
		if parseErr != nil || page.Scheme != first.Scheme || page.Host != first.Host || seen[next] {
			return nil, errors.New("mollie returned an invalid next page")
		}
		seen[next] = true
		raw, getErr := c.getJSON(ctx, next)
		if getErr != nil {
			return nil, getErr
		}
		var answer struct {
			Embedded map[string][]struct {
				ID     string `json:"id"`
				Status string `json:"status"`
			} `json:"_embedded"`
			Links struct {
				Next *struct {
					Href string `json:"href"`
				} `json:"next"`
			} `json:"_links"`
		}
		if err = json.Unmarshal(raw, &answer); err != nil {
			return nil, fmt.Errorf("decode Mollie %s: %w", kind, err)
		}
		for _, object := range answer.Embedded[kind] {
			if object.ID != "" && object.Status != "canceled" && object.Status != "completed" {
				ids = append(ids, object.ID)
			}
		}
		next = ""
		if answer.Links.Next != nil {
			next = answer.Links.Next.Href
		}
	}
	return ids, nil
}

func (c *Client) deleteObject(ctx context.Context, path string) error {
	u, err := c.mollieURL(path)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodDelete, u.String(), nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+c.apiKey)
	req.Header.Set("Accept", "application/json")
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return &APIError{StatusCode: resp.StatusCode, Message: string(body)}
	}
	return nil
}
