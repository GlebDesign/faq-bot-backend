package handlers

import (
	"bytes"
	"encoding/json"
	"net/http"

	"faqbot/backend/internal/handlers/dto"
	"faqbot/backend/internal/models"
	"faqbot/backend/internal/service"
)

const widgetMessagesPath = "/api/v1/widget/messages"

type WidgetChatHandler struct {
	sessions WidgetSessionVerifier
	chat     *service.Chat
}

func NewWidgetChatHandler(sessions WidgetSessionVerifier, chat *service.Chat) *WidgetChatHandler {
	return &WidgetChatHandler{sessions: sessions, chat: chat}
}

func (h *WidgetChatHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	post := r.Method == http.MethodPost
	if !post && r.Method != http.MethodGet {
		cabinetMethodNotAllowed(w, "GET, POST, OPTIONS")
		return
	}
	fetchSite := r.Header.Get("Sec-Fetch-Site")
	requireOrigin := post || (fetchSite != "" && fetchSite != "same-origin" && fetchSite != "none")
	session, err := verifyWidgetRequest(r, h.sessions, requireOrigin)
	if err != nil {
		writeChatError(w, err)
		return
	}
	if post {
		h.post(w, r, session)
		return
	}
	limit, cursor, err := cabinetPage(r.URL.RawQuery)
	if err != nil {
		writeChatError(w, err)
		return
	}
	items, next, err := h.chat.ListWidgetMessages(r.Context(), session, limit, cursor)
	if err != nil {
		writeChatError(w, err)
		return
	}
	writeMessagePage(w, items, next)
}

func (h *WidgetChatHandler) post(w http.ResponseWriter, r *http.Request, session models.VerifiedWidgetSession) {
	if len(r.Header.Values("Idempotency-Key")) != 1 || r.URL.RawQuery != "" {
		writeChatError(w, service.ErrInvalidChat)
		return
	}
	in, err := decodeMessage(w, r)
	if err != nil {
		writeChatError(w, err)
		return
	}
	op, err := h.chat.SendWidgetMessage(r.Context(), session, r.Header.Get("Idempotency-Key"), in.ConversationID, in.Message)
	if err != nil && op.State != "failed" && op.State != "cancelled" {
		writeChatError(w, err)
		return
	}
	if _, err := verifyWidgetRequest(r, h.sessions, true); err != nil {
		writeChatError(w, err)
		return
	}
	switch op.State {
	case "accepted", "generating":
		w.Header().Set("Retry-After", "1")
		writeJSON(w, http.StatusAccepted, dto.ChatOperation{
			OperationID: op.ID, MessageID: op.MessageID, ConversationID: session.ConversationID, Status: op.State,
		})
	case "completed", "no_answer":
		answer, ok := replayWidgetAnswer(op, session.ConversationID)
		if !ok {
			writeChatError(w, errInvalidChatResult)
			return
		}
		writeJSON(w, http.StatusOK, answer)
	case "failed", "cancelled":
		writeChatFailure(w, op)
	default:
		writeChatError(w, errInvalidChatResult)
	}
}

func replayWidgetAnswer(op models.AIRequest, conversationID string) (dto.ChatAnswer, bool) {
	var saved struct {
		dto.ChatAnswer
		HasAnswer         *bool  `json:"has_answer"`
		RemainingRequests *int64 `json:"remaining_requests"`
	}
	dec := json.NewDecoder(bytes.NewReader(op.Result))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&saved); err != nil {
		return dto.ChatAnswer{}, false
	}
	answer := saved.ChatAnswer
	completed := op.State == "completed"
	if answer.MessageID != op.MessageID || answer.ConversationID != conversationID || answer.Status != op.State ||
		!validChatResultText(answer.Answer, 10000) || saved.HasAnswer == nil || *saved.HasAnswer != completed ||
		answer.Sources == nil || (!completed && len(answer.Sources) != 0) || saved.RemainingRequests == nil ||
		*saved.RemainingRequests < 0 {
		return dto.ChatAnswer{}, false
	}
	for _, source := range answer.Sources {
		if !requestIDPattern.MatchString(source.CitationID) || !validChatResultText(source.DisplayName, 200) ||
			!validChatResultText(source.Locator, 200) || !validChatResultText(source.Excerpt, 1000) {
			return dto.ChatAnswer{}, false
		}
	}
	answer.HasAnswer, answer.RemainingRequests = *saved.HasAnswer, *saved.RemainingRequests
	return answer, true
}
