package grpc

import (
	"context"

	"frameworks/api_ticketing/internal/chatwoot"
	deckhandpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/deckhand"
)

// customerMessages converts the messages a customer may read. Private notes are
// written by agents for each other, and chatwootMsgToProto converts none.
func (s *Server) customerMessages(msgs []chatwoot.Message) []*deckhandpb.DeckhandMessage {
	result := make([]*deckhandpb.DeckhandMessage, 0, len(msgs))
	for i := range msgs {
		if msg := s.chatwootMsgToProto(&msgs[i]); msg != nil {
			result = append(result, msg)
		}
	}
	return result
}

// newestCustomerMessages returns the newest messages of a conversation a
// customer may read, oldest first and at most limit. It reads older pages while
// private notes leave fewer than that.
func (s *Server) newestCustomerMessages(ctx context.Context, convID int64, limit int) ([]*deckhandpb.DeckhandMessage, error) {
	var result []*deckhandpb.DeckhandMessage
	before := int64(0)
	for {
		msgs, err := s.chatwoot.ListMessagesBefore(ctx, convID, before)
		if err != nil {
			return nil, err
		}
		result = append(s.customerMessages(msgs), result...)
		oldest := before
		for _, msg := range msgs {
			if oldest == 0 || msg.ID < oldest {
				oldest = msg.ID
			}
		}
		if len(result) >= limit || len(msgs) < chatwoot.MessagePageSize || oldest == before {
			return result[max(0, len(result)-limit):], nil
		}
		before = oldest
	}
}

// customerConversation converts a conversation for its customer. Chatwoot sends
// only the newest message along; when that is a private note, the preview and
// the update time come from the newest message the customer may read.
func (s *Server) customerConversation(ctx context.Context, conv *chatwoot.Conversation) *deckhandpb.DeckhandConversation {
	result := s.chatwootConvToProto(conv)
	if n := len(conv.Messages); n == 0 || !conv.Messages[n-1].Private || result.GetLastMessage() != nil {
		return result
	}
	newest, err := s.newestCustomerMessages(ctx, conv.ID, 1)
	if err != nil {
		s.logger.WithError(err).WithField("conversation_id", conv.ID).Warn("Conversation is returned without its last message")
		return result
	}
	if len(newest) > 0 {
		setLastMessage(result, newest[0])
	}
	return result
}

func setLastMessage(conv *deckhandpb.DeckhandConversation, msg *deckhandpb.DeckhandMessage) {
	conv.LastMessage = msg
	if msg.GetCreatedAt() != nil {
		conv.UpdatedAt = msg.GetCreatedAt()
	}
}
