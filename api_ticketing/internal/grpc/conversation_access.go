package grpc

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"frameworks/api_ticketing/internal/chatwoot"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/middleware"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// callerTenant returns the customer a request acts for. A service acts for the
// customer the request names, or else the one in its metadata. A user, API-token
// or wallet credential acts only for its own customer.
func callerTenant(ctx context.Context, requested string) (string, error) {
	own := middleware.GetTenantID(ctx)
	if middleware.IsServiceCall(ctx) && requested != "" {
		return requested, nil
	}
	if own == "" {
		return "", status.Error(codes.InvalidArgument, "tenant_id required")
	}
	if requested != "" && requested != own {
		return "", status.Error(codes.PermissionDenied, "tenant_id mismatch")
	}
	return own, nil
}

// ownConversation loads a conversation of the calling customer. Conversation
// numbers are sequential, so an unknown one and one of another customer get the
// same answer.
func (s *Server) ownConversation(ctx context.Context, convID int64) (*chatwoot.Conversation, error) {
	tenantID, err := callerTenant(ctx, "")
	if err != nil {
		return nil, err
	}
	conv, err := s.chatwoot.GetConversation(ctx, convID)
	if err != nil {
		s.logger.WithError(err).Error("Failed to get conversation")
		return nil, status.Error(codes.Internal, "failed to get conversation")
	}
	if conv == nil {
		return nil, status.Error(codes.NotFound, "conversation not found")
	}
	var contact *chatwoot.Contact
	if recordedTenant(conv) == "" {
		contact, err = s.chatwoot.GetContactBySourceID(ctx, tenantID)
		if err != nil {
			s.logger.WithError(err).Error("Failed to find contact for conversation ownership")
			return nil, status.Error(codes.Internal, "failed to get conversation")
		}
	}
	if !conversationBelongsTo(conv, tenantID, contact) {
		s.logger.WithField("tenant_id", tenantID).WithField("conversation_id", convID).
			Warn("Refused a conversation that does not belong to the calling tenant")
		return nil, status.Error(codes.NotFound, "conversation not found")
	}
	return conv, nil
}

// ownConversationResult is the request metric label for an ownConversation error.
func ownConversationResult(err error) string {
	if status.Code(err) == codes.NotFound {
		return "not_found"
	}
	return "error"
}

// recordedTenant is the customer Chatwoot records for a conversation: its
// tenant_id attribute, or else the identifier of its contact.
func recordedTenant(conv *chatwoot.Conversation) string {
	if tenantID := conv.CustomAttributes["tenant_id"]; tenantID != "" {
		return tenantID
	}
	if conv.Meta != nil && conv.Meta.Sender != nil {
		return conv.Meta.Sender.Identifier
	}
	return ""
}

// conversationBelongsTo reports whether a conversation is tenantID's. contact is
// that customer's contact and decides only when no customer is recorded.
func conversationBelongsTo(conv *chatwoot.Conversation, tenantID string, contact *chatwoot.Contact) bool {
	if recorded := recordedTenant(conv); recorded != "" {
		return recorded == tenantID
	}
	return underContact(conv, contact)
}

func underContact(conv *chatwoot.Conversation, contact *chatwoot.Contact) bool {
	return contact != nil && conv.Meta != nil && conv.Meta.Sender != nil && conv.Meta.Sender.ID == contact.ID
}

// tenantConversations returns every conversation of tenantID, the most recently
// active first: those of the customer's contact, then the ones recorded for the
// customer under another contact. Chatwoot's list of a contact's conversations
// ends after 20 and has no pages, so they are queried by source ID.
func (s *Server) tenantConversations(ctx context.Context, tenantID string) ([]chatwoot.Conversation, error) {
	contact, err := s.chatwoot.GetContactBySourceID(ctx, tenantID)
	if err != nil {
		return nil, fmt.Errorf("find contact: %w", err)
	}
	var convs []chatwoot.Conversation
	seen := make(map[int64]bool)
	collect := func(conv chatwoot.Conversation) (bool, error) {
		if conversationBelongsTo(&conv, tenantID, contact) {
			convs = append(convs, conv)
		}
		return true, nil
	}
	if contact != nil {
		for _, inbox := range contact.ContactInboxes {
			if inbox.SourceID == "" {
				continue
			}
			if err = eachConversation(seen, func(page int) ([]chatwoot.Conversation, error) {
				return s.chatwoot.SearchConversations(ctx, inbox.SourceID, "", page)
			}, collect); err != nil {
				return nil, err
			}
		}
	}
	err = eachConversation(seen, func(page int) ([]chatwoot.Conversation, error) {
		return s.chatwoot.ListTenantConversations(ctx, tenantID, page)
	}, collect)
	if errors.Is(err, chatwoot.ErrTenantAttributeUndefined) {
		s.logger.WithField("tenant_id", tenantID).
			Error("Define the tenant_id conversation attribute in Chatwoot; conversations under another contact are left out of the support list")
		err = nil
	}
	if err != nil {
		return nil, err
	}
	slices.SortFunc(convs, func(a, b chatwoot.Conversation) int {
		return cmp.Or(cmp.Compare(b.LastActivityAt, a.LastActivityAt), cmp.Compare(b.ID, a.ID))
	})
	return convs, nil
}

// searchTenantConversations returns the first limit conversations of tenantID
// with a message containing query. Chatwoot searches those of the customer's
// contact. The ones recorded for the customer under another contact follow, and
// their messages are matched here because Chatwoot cannot combine a text search
// with the tenant_id attribute.
func (s *Server) searchTenantConversations(ctx context.Context, tenantID, query string, limit int) ([]chatwoot.Conversation, error) {
	contact, err := s.chatwoot.GetContactBySourceID(ctx, tenantID)
	if err != nil {
		return nil, fmt.Errorf("find contact: %w", err)
	}

	var matches []chatwoot.Conversation
	seen := make(map[int64]bool)
	contactSearched := false
	if contact != nil {
		for _, inbox := range contact.ContactInboxes {
			if inbox.SourceID == "" {
				continue
			}
			contactSearched = true
			err = eachConversation(seen, func(page int) ([]chatwoot.Conversation, error) {
				return s.chatwoot.SearchConversations(ctx, inbox.SourceID, query, page)
			}, func(conv chatwoot.Conversation) (bool, error) {
				if !conversationBelongsTo(&conv, tenantID, contact) {
					return true, nil
				}
				// Chatwoot also matches notes and activity messages.
				found, matchErr := s.conversationContains(ctx, conv.ID, query)
				if matchErr != nil {
					return false, matchErr
				}
				if found {
					matches = append(matches, conv)
				}
				return len(matches) < limit, nil
			})
			if err != nil || len(matches) >= limit {
				return matches, err
			}
		}
	}

	err = eachConversation(seen, func(page int) ([]chatwoot.Conversation, error) {
		return s.chatwoot.ListTenantConversations(ctx, tenantID, page)
	}, func(conv chatwoot.Conversation) (bool, error) {
		if contactSearched && underContact(&conv, contact) || !conversationBelongsTo(&conv, tenantID, contact) {
			return true, nil
		}
		found, matchErr := s.conversationContains(ctx, conv.ID, query)
		if matchErr != nil {
			return false, matchErr
		}
		if found {
			matches = append(matches, conv)
		}
		return len(matches) < limit, nil
	})
	if errors.Is(err, chatwoot.ErrTenantAttributeUndefined) {
		s.logger.WithField("tenant_id", tenantID).
			Error("Define the tenant_id conversation attribute in Chatwoot; conversations under another contact are left out of support search")
		return matches, nil
	}
	return matches, err
}

// eachConversation visits the conversations of consecutive pages that are not in
// seen, once each, until visit returns false or a page repeats earlier ones.
func eachConversation(seen map[int64]bool, load func(page int) ([]chatwoot.Conversation, error), visit func(chatwoot.Conversation) (bool, error)) error {
	loaded := make(map[int64]bool)
	for page := 1; ; page++ {
		convs, err := load(page)
		if err != nil {
			return err
		}
		before := len(loaded)
		for _, conv := range convs {
			loaded[conv.ID] = true
			if seen[conv.ID] {
				continue
			}
			seen[conv.ID] = true
			more, visitErr := visit(conv)
			if visitErr != nil || !more {
				return visitErr
			}
		}
		if len(loaded) == before {
			return nil
		}
	}
}

// conversationContains reports whether a message the customer may read contains
// query, ignoring case.
func (s *Server) conversationContains(ctx context.Context, convID int64, query string) (bool, error) {
	query = strings.ToLower(query)
	before := int64(0)
	for {
		msgs, err := s.chatwoot.ListMessagesBefore(ctx, convID, before)
		if err != nil {
			return false, err
		}
		oldest := before
		for _, msg := range msgs {
			if msg.ForCustomer() && strings.Contains(strings.ToLower(msg.Content), query) {
				return true, nil
			}
			if oldest == 0 || msg.ID < oldest {
				oldest = msg.ID
			}
		}
		if len(msgs) == 0 || oldest == before {
			return false, nil
		}
		before = oldest
	}
}
