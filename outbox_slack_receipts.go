package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

const (
	slackAPIBaseURL = "https://slack.com/api"

	// slackOutboxMetadataEventType identifies quartermaster outbox delivery
	// receipts attached to Slack messages via chat.postMessage metadata.
	// Slack restricts event_type to <=100 characters of letters, digits,
	// underscores, and hyphens.
	slackOutboxMetadataEventType = "quartermaster_outbox_delivery"

	// slackMetadataMaxBytes is Slack's documented maximum serialized byte
	// length for the entire chat.postMessage metadata object.
	slackMetadataMaxBytes = 4000

	slackHistoryDefaultLimit    = 200
	slackHistoryDefaultMaxPages = 10
	slackHistoryMaxBodyBytes    = 4 << 20
	slackErrorSnippetBytes      = 4 << 10
	slackHTTPTimeout            = 15 * time.Second
)

// slackMessageMetadata is the Slack message metadata envelope sent on
// chat.postMessage and returned by conversations.history with
// include_all_metadata=true.
type slackMessageMetadata struct {
	EventType    string                     `json:"event_type"`
	EventPayload slackOutboxMetadataPayload `json:"event_payload"`
}

// slackOutboxMetadataPayload carries the outbox surface and stable effect IDs
// announced by one Slack message.
type slackOutboxMetadataPayload struct {
	Surface   string   `json:"surface"`
	EffectIDs []string `json:"effect_ids"`
}

// slackOutboxClient qualifies digest/slack for bot-token deliveries: it tags
// chat.postMessage requests with announced effect IDs in Slack message
// metadata and answers OutboxReceipts by reading message metadata back from
// conversations.history (include_all_metadata=true).
//
// Incoming webhooks (QUARTERMASTER_DIGEST_SLACK_WEBHOOK) have no read path and
// no message metadata, so they remain unqualified.
//
// Slack chat.postMessage does not deduplicate or fence late-arriving HTTP
// requests on the server, so OutboxReceipts answers true only for effect IDs
// observed in matching message metadata and omits absent IDs rather than
// answering false. Pre-send crashes are fenced separately by outboxPass
// PreSendFence (outbox_intent.go).
type slackOutboxClient struct {
	apiBaseURL string
	token      string
	channel    string
	client     *http.Client
	pageLimit  int
	maxPages   int
	timeout    time.Duration
}

// newSlackOutboxClientFromEnv constructs a qualified Slack outbox client when
// bot-token delivery is active (token and channel set, incoming webhook unset).
// When an incoming webhook is configured (which sendSlack prefers) or bot
// credentials are incomplete, it returns nil and Slack stays unqualified.
func newSlackOutboxClientFromEnv(getenv func(string) string) *slackOutboxClient {
	if getenv == nil {
		return nil
	}
	if strings.TrimSpace(getenv(envSlackWebhook)) != "" {
		return nil
	}
	token := strings.TrimSpace(getenv(envSlackToken))
	channel := strings.TrimSpace(getenv(envSlackChannel))
	if token == "" || channel == "" {
		return nil
	}
	return newSlackOutboxClient(slackAPIBaseURL, token, channel, nil)
}

func newSlackOutboxClient(apiBaseURL, token, channel string, client *http.Client) *slackOutboxClient {
	base := strings.TrimRight(strings.TrimSpace(apiBaseURL), "/")
	if base == "" {
		base = slackAPIBaseURL
	}
	return &slackOutboxClient{
		apiBaseURL: base,
		token:      token,
		channel:    channel,
		client:     client,
		pageLimit:  slackHistoryDefaultLimit,
		maxPages:   slackHistoryDefaultMaxPages,
		timeout:    slackHTTPTimeout,
	}
}

func (c *slackOutboxClient) endpoint(method string) string {
	base := strings.TrimRight(strings.TrimSpace(c.apiBaseURL), "/")
	if base == "" {
		base = slackAPIBaseURL
	}
	return base + "/" + strings.TrimLeft(method, "/")
}

func (c *slackOutboxClient) httpClient() *http.Client {
	if c.client != nil {
		return c.client
	}
	return http.DefaultClient
}

func (c *slackOutboxClient) requestTimeout() time.Duration {
	if c.timeout > 0 {
		return c.timeout
	}
	return slackHTTPTimeout
}

// slackOutboxMetadata builds the Slack message metadata carrying surface's
// announced effect IDs. It returns nil when there are no effect IDs or when
// the serialized metadata object would exceed Slack's 4,000-byte limit (so we
// never send an oversized object that Slack would silently drop).
func slackOutboxMetadata(surface string, effects []OutboxIntent) *slackMessageMetadata {
	if len(effects) == 0 {
		return nil
	}
	seen := make(map[string]bool, len(effects))
	ids := make([]string, 0, len(effects))
	for _, in := range effects {
		id := strings.TrimSpace(in.EffectID())
		if id == "" || seen[id] {
			continue
		}
		seen[id] = true
		ids = append(ids, id)
	}
	if len(ids) == 0 {
		return nil
	}
	meta := &slackMessageMetadata{
		EventType: slackOutboxMetadataEventType,
		EventPayload: slackOutboxMetadataPayload{
			Surface:   surface,
			EffectIDs: ids,
		},
	}
	raw, err := json.Marshal(meta)
	if err != nil || len(raw) > slackMetadataMaxBytes {
		return nil
	}
	return meta
}

// PostMessage posts msg to the configured Slack channel via chat.postMessage,
// attaching any announced effect IDs as Slack message metadata.
func (c *slackOutboxClient) PostMessage(msg string, effects []OutboxIntent) error {
	if c == nil || c.token == "" || c.channel == "" {
		return fmt.Errorf("set %s, or %s and %s", envSlackWebhook, envSlackToken, envSlackChannel)
	}
	return slackPostMessage(c.apiBaseURL, c.token, c.channel, msg, effects, c.post)
}

// slackPostMessage posts msg to Slack's chat.postMessage API, attaching
// announced effect IDs as message metadata when present and within Slack's
// 4,000-byte metadata budget.
func slackPostMessage(apiBaseURL, token, channel, msg string, effects []OutboxIntent, post func(url string, header http.Header, body []byte) ([]byte, error)) error {
	base := strings.TrimRight(strings.TrimSpace(apiBaseURL), "/")
	if base == "" {
		base = slackAPIBaseURL
	}
	req := struct {
		Channel  string                `json:"channel"`
		Text     string                `json:"text"`
		Metadata *slackMessageMetadata `json:"metadata,omitempty"`
	}{
		Channel:  channel,
		Text:     msg,
		Metadata: slackOutboxMetadata(outboxDigestChannel(OutboxDestSlack), effects),
	}
	body, err := json.Marshal(req)
	if err != nil {
		return fmt.Errorf("marshal chat.postMessage request: %w", err)
	}
	out, err := post(base+"/chat.postMessage", http.Header{
		"Content-Type":  {"application/json; charset=utf-8"},
		"Authorization": {"Bearer " + token},
	}, body)
	if err != nil {
		return slackPostOutcome(err)
	}
	var resp struct {
		OK       bool   `json:"ok"`
		Error    string `json:"error"`
		Needed   string `json:"needed"`
		Provided string `json:"provided"`
	}
	if err := json.Unmarshal(out, &resp); err != nil {
		// Slack answered 2xx with something unreadable: it may have posted.
		return outboxDeliveryUnknown(err)
	}
	if !resp.OK {
		errCode := strings.TrimSpace(resp.Error)
		err := fmt.Errorf("chat.postMessage: %s", formatSlackAPIError(resp.Error, resp.Needed, resp.Provided))
		// Slack documents fatal_error as an error that may occur after the
		// message was already processed; an empty error code on ok:false is
		// likewise ambiguous. Fail closed so held intents settle via receipts.
		if errCode == "" || errCode == "fatal_error" {
			return outboxDeliveryUnknown(err)
		}
		return err
	}
	return nil
}

// OutboxReceipts queries Slack conversations.history with
// include_all_metadata=true and answers true for every requested effect ID
// found in matching quartermaster_outbox_delivery metadata for digest/slack.
//
// Absent IDs are omitted rather than answered false because Slack
// chat.postMessage does not deduplicate or fence late-arriving HTTP requests.
// If the scan reaches maxPages with valid cursors and has_more still true, it
// returns the receipts found so far (omitting unfound IDs) so active channels
// with >2,000 messages still settle confirmed page-1 receipts, keep unfound
// dispatched intents held without wedging future digests, and allow never-
// dispatched staged intents to fence and release. Any transport, auth, scope,
// channel, or malformed-pagination error fails closed so held intents stay held.
func (c *slackOutboxClient) OutboxReceipts(effectIDs []string) (map[string]bool, error) {
	want := make(map[string]bool, len(effectIDs))
	for _, id := range effectIDs {
		id = strings.TrimSpace(id)
		if id != "" {
			want[id] = true
		}
	}
	if len(want) == 0 {
		return map[string]bool{}, nil
	}
	if c == nil || c.token == "" || c.channel == "" {
		return nil, errors.New("slack receipts: missing token or channel")
	}
	channelID, err := c.resolveHistoryChannel()
	if err != nil {
		return nil, err
	}
	return c.scanHistoryReceipts(channelID, want)
}

func (c *slackOutboxClient) scanHistoryReceipts(channelID string, want map[string]bool) (map[string]bool, error) {
	limit := c.pageLimit
	if limit <= 0 {
		limit = slackHistoryDefaultLimit
	}
	maxPages := c.maxPages
	if maxPages <= 0 {
		maxPages = slackHistoryDefaultMaxPages
	}
	found := make(map[string]bool, len(want))
	seenCursors := map[string]bool{}
	cursor := ""
	for page := 1; page <= maxPages; page++ {
		resp, err := c.fetchHistoryPage(channelID, limit, cursor)
		if err != nil {
			return nil, err
		}
		collectSlackHistoryEffects(resp.Messages, want, found)
		if len(found) == len(want) || !resp.HasMore {
			return found, nil
		}
		next := strings.TrimSpace(resp.ResponseMetadata.NextCursor)
		if next == "" {
			return nil, errors.New("conversations.history: has_more is true with empty next_cursor")
		}
		if seenCursors[next] {
			return nil, errors.New("conversations.history: repeated pagination cursor")
		}
		seenCursors[next] = true
		cursor = next
	}
	return found, nil
}

type slackHistoryMessage struct {
	Metadata *struct {
		EventType    string          `json:"event_type"`
		EventPayload json.RawMessage `json:"event_payload"`
	} `json:"metadata"`
}

type slackHistoryResponse struct {
	OK               bool                  `json:"ok"`
	Error            string                `json:"error"`
	Needed           string                `json:"needed"`
	Provided         string                `json:"provided"`
	Messages         []slackHistoryMessage `json:"messages"`
	HasMore          bool                  `json:"has_more"`
	ResponseMetadata struct {
		NextCursor string `json:"next_cursor"`
	} `json:"response_metadata"`
}

func collectSlackHistoryEffects(messages []slackHistoryMessage, want, found map[string]bool) {
	surface := outboxDigestChannel(OutboxDestSlack)
	for _, msg := range messages {
		if msg.Metadata == nil || msg.Metadata.EventType != slackOutboxMetadataEventType {
			continue
		}
		var payload slackOutboxMetadataPayload
		if err := json.Unmarshal(msg.Metadata.EventPayload, &payload); err != nil {
			continue
		}
		if payload.Surface != surface {
			continue
		}
		for _, id := range payload.EffectIDs {
			if want[id] {
				found[id] = true
			}
		}
	}
}

func (c *slackOutboxClient) fetchHistoryPage(channelID string, limit int, cursor string) (slackHistoryResponse, error) {
	params := url.Values{
		"channel":              {channelID},
		"include_all_metadata": {"true"},
		"limit":                {strconv.Itoa(limit)},
	}
	if cursor != "" {
		params.Set("cursor", cursor)
	}
	rawURL := c.endpoint("conversations.history") + "?" + params.Encode()
	body, err := c.do(http.MethodGet, rawURL, http.Header{
		"Authorization": {"Bearer " + c.token},
	}, nil, slackHistoryMaxBodyBytes)
	if err != nil {
		return slackHistoryResponse{}, fmt.Errorf("conversations.history: %w", err)
	}
	var resp slackHistoryResponse
	if err := json.Unmarshal(body, &resp); err != nil {
		return slackHistoryResponse{}, fmt.Errorf("conversations.history: decode response: %w", err)
	}
	if !resp.OK {
		return slackHistoryResponse{}, fmt.Errorf("conversations.history: %s", formatSlackAPIError(resp.Error, resp.Needed, resp.Provided))
	}
	return resp, nil
}

// resolveHistoryChannel returns the Slack conversation ID required by
// conversations.history. chat.postMessage accepts a user ID (U... or W...) to
// DM a user, whereas conversations.history requires the DM conversation ID
// (D...), resolved via conversations.open.
func (c *slackOutboxClient) resolveHistoryChannel() (string, error) {
	if !isSlackUserID(c.channel) {
		return c.channel, nil
	}
	reqBody, err := json.Marshal(struct {
		Users string `json:"users"`
	}{Users: c.channel})
	if err != nil {
		return "", fmt.Errorf("conversations.open: marshal request: %w", err)
	}
	out, err := c.do(http.MethodPost, c.endpoint("conversations.open"), http.Header{
		"Content-Type":  {"application/json; charset=utf-8"},
		"Authorization": {"Bearer " + c.token},
	}, reqBody, 1<<20)
	if err != nil {
		return "", fmt.Errorf("conversations.open: %w", err)
	}
	var resp struct {
		OK       bool   `json:"ok"`
		Error    string `json:"error"`
		Needed   string `json:"needed"`
		Provided string `json:"provided"`
		Channel  struct {
			ID string `json:"id"`
		} `json:"channel"`
	}
	if err := json.Unmarshal(out, &resp); err != nil {
		return "", fmt.Errorf("conversations.open: decode response: %w", err)
	}
	if !resp.OK {
		return "", fmt.Errorf("conversations.open: %s", formatSlackAPIError(resp.Error, resp.Needed, resp.Provided))
	}
	id := strings.TrimSpace(resp.Channel.ID)
	if id == "" {
		return "", errors.New("conversations.open: response missing channel.id")
	}
	return id, nil
}

func isSlackUserID(channel string) bool {
	return len(channel) > 1 && (channel[0] == 'U' || channel[0] == 'W')
}

func (c *slackOutboxClient) post(rawURL string, header http.Header, body []byte) ([]byte, error) {
	return c.do(http.MethodPost, rawURL, header, body, 1<<20)
}

func (c *slackOutboxClient) do(method, rawURL string, header http.Header, body []byte, maxBytes int64) ([]byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), c.requestTimeout())
	defer cancel()
	var reader io.Reader
	if body != nil {
		reader = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, rawURL, reader)
	if err != nil {
		return nil, fmt.Errorf("build request: %w", err)
	}
	req.Header = header
	resp, err := c.httpClient().Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode/100 != 2 {
		snippet, _ := io.ReadAll(io.LimitReader(resp.Body, slackErrorSnippetBytes))
		return snippet, fmt.Errorf("HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(snippet)))
	}
	out, err := io.ReadAll(io.LimitReader(resp.Body, maxBytes+1))
	if err != nil {
		return nil, outboxDeliveryUnknown(fmt.Errorf("read response: %w", err))
	}
	if int64(len(out)) > maxBytes {
		return nil, outboxDeliveryUnknown(fmt.Errorf("response exceeded %d bytes", maxBytes))
	}
	return out, nil
}

func formatSlackAPIError(code, needed, provided string) string {
	code = strings.TrimSpace(code)
	if code == "" {
		code = "unknown_error"
	}
	if needed != "" {
		if provided != "" {
			return fmt.Sprintf("%s (needed %s, provided %s)", code, needed, provided)
		}
		return fmt.Sprintf("%s (needed %s)", code, needed)
	}
	return code
}
