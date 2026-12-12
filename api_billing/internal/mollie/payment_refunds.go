package mollie

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"sort"
	"strings"
	"time"

	"github.com/shopspring/decimal"
)

// paymentRefundMaxPages bounds one payment's refund history read; a payment
// has a handful of refunds at most.
const paymentRefundMaxPages = 20

// PaymentRefund is one refund of a Mollie payment with its own ID and status:
// queued, pending, processing, refunded, failed or canceled.
type PaymentRefund struct {
	ID, Status, Currency string
	AmountMinor          int64
	CreatedAt            time.Time
}

// ListPaymentRefunds returns every refund of a payment, oldest first.
func (c *Client) ListPaymentRefunds(ctx context.Context, paymentID string) ([]PaymentRefund, error) {
	base, err := c.mollieURL("v2/payments/" + url.PathEscape(paymentID) + "/refunds")
	if err != nil {
		return nil, err
	}
	q := base.Query()
	q.Set("limit", "250")
	base.RawQuery = q.Encode()
	next := base.String()
	var out []PaymentRefund
	for page := 0; next != ""; page++ {
		if page == paymentRefundMaxPages {
			return nil, fmt.Errorf("mollie payment %s has more than %d pages of refunds", paymentID, paymentRefundMaxPages)
		}
		raw, getErr := c.getJSON(ctx, next)
		if getErr != nil {
			return nil, fmt.Errorf("list Mollie refunds of %s: %w", paymentID, getErr)
		}
		var list struct {
			Embedded struct {
				Refunds []struct {
					ID     string `json:"id"`
					Status string `json:"status"`
					Amount struct {
						Value    string `json:"value"`
						Currency string `json:"currency"`
					} `json:"amount"`
					CreatedAt time.Time `json:"createdAt"`
				} `json:"refunds"`
			} `json:"_embedded"`
			Links struct {
				Next *struct {
					Href string `json:"href"`
				} `json:"next"`
			} `json:"_links"`
		}
		if err = json.Unmarshal(raw, &list); err != nil {
			return nil, fmt.Errorf("decode Mollie refunds of %s: %w", paymentID, err)
		}
		for _, refund := range list.Embedded.Refunds {
			amount, parseErr := decimal.NewFromString(refund.Amount.Value)
			if parseErr != nil || refund.ID == "" {
				return nil, fmt.Errorf("mollie refund %q of %s has no usable amount", refund.ID, paymentID)
			}
			out = append(out, PaymentRefund{
				ID: refund.ID, Status: strings.ToLower(refund.Status), Currency: strings.ToUpper(refund.Amount.Currency),
				AmountMinor: amount.Shift(2).Round(0).IntPart(), CreatedAt: refund.CreatedAt,
			})
		}
		next = ""
		if list.Links.Next != nil {
			next = list.Links.Next.Href
		}
	}
	sort.SliceStable(out, func(i, j int) bool {
		if !out[i].CreatedAt.Equal(out[j].CreatedAt) {
			return out[i].CreatedAt.Before(out[j].CreatedAt)
		}
		return out[i].ID < out[j].ID
	})
	return out, nil
}
