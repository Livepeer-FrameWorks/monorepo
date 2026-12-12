package platformissues

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"frameworks/api_incidents/internal/database/lookoutdb"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/database"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/periodic"
	pb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/lookout"

	"github.com/google/uuid"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/types/known/timestamppb"
)

type DiscordWorker struct {
	Service *Service
	Logger  logging.Logger
	HTTP    *http.Client
}

type discordClaim struct {
	delivery lookoutdb.LookoutPlatformIssueUpdate
	publicID string
	webhook  *url.URL
}

type discordResult struct {
	state     string
	messageID string
	detail    string
	delay     time.Duration
}

func (w *DiscordWorker) Run(ctx context.Context) {
	ticker := periodic.NewTicker(5 * time.Second)
	defer ticker.Stop()
	for {
		for range 10 {
			more, err := w.process(ctx)
			if err != nil && ctx.Err() == nil {
				w.Logger.WithError(err).Warn("Public Discord delivery worker failed")
			}
			if err != nil || !more || ctx.Err() != nil {
				break
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (w *DiscordWorker) process(ctx context.Context) (bool, error) {
	cfg := w.Service.Settings()
	target, endpoint := webhookTarget(cfg.DiscordURL)
	var claim discordClaim
	var advanced bool
	err := database.WithRetryablePostgresTx(ctx, w.Service.DB, nil, func(tx *sql.Tx) error {
		claim, advanced = discordClaim{}, false
		q := lookoutdb.New(tx)
		row, err := q.LockNextPlatformIssueDelivery(ctx, w.Service.TenantID)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		advanced = true
		if row.DeliveryState == "sending" && row.DiscordMessageID == "" {
			return settleDiscord(ctx, q, row, discordResult{state: "uncertain", detail: "Discord create may have succeeded before the lease expired"})
		}
		issue, err := q.GetPlatformIssue(ctx, lookoutdb.GetPlatformIssueParams{TenantID: row.TenantID, ID: row.IssueID})
		if err != nil {
			return err
		}
		messageID := row.DiscordMessageID
		if messageID == "" {
			messageID, err = q.FindPlatformIssueDiscordMessage(ctx, lookoutdb.FindPlatformIssueDiscordMessageParams{
				TenantID: row.TenantID, IssueID: row.IssueID, Revision: row.Revision, WebhookID: row.WebhookID,
			})
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return err
			}
		}
		row, err = q.ClaimPlatformIssueDelivery(ctx, lookoutdb.ClaimPlatformIssueDeliveryParams{
			TenantID: row.TenantID, IssueID: row.IssueID, Revision: row.Revision, LeaseToken: uuid.NewString(),
			DiscordMessageID: messageID,
		})
		if err != nil {
			return err
		}
		if (issue.Withdrawn && !row.Withdrawal) || (row.Withdrawal && messageID == "") {
			return settleDiscord(ctx, q, row, discordResult{state: "disabled"})
		}
		if target == "" || target != row.WebhookID {
			return settleDiscord(ctx, q, row, discordResult{state: "failed", messageID: messageID, detail: "Original public Discord webhook is unavailable"})
		}
		claim = discordClaim{delivery: row, publicID: issue.PublicID, webhook: endpoint}
		return nil
	})
	if err != nil || claim.webhook == nil {
		return advanced, err
	}

	attemptCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	result := w.send(attemptCtx, claim, cfg.MarketingURL)
	cancel()

	settleCtx, settleCancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer settleCancel()
	err = database.RetryPostgres(settleCtx, database.DefaultRetryAttempts, 25*time.Millisecond, func() error {
		return settleDiscord(settleCtx, lookoutdb.New(w.Service.DB), claim.delivery, result)
	})
	if result.state == "failed" || result.state == "uncertain" {
		w.Logger.WithFields(logging.Fields{"public_issue_id": claim.publicID, "revision": claim.delivery.Revision, "state": result.state}).
			Warn("Public Discord delivery requires operator action")
	}
	return advanced, err
}

func settleDiscord(ctx context.Context, q *lookoutdb.Queries, row lookoutdb.LookoutPlatformIssueUpdate, result discordResult) error {
	_, err := q.SettlePlatformIssueDelivery(ctx, lookoutdb.SettlePlatformIssueDeliveryParams{
		TenantID: row.TenantID, IssueID: row.IssueID, Revision: row.Revision, LeaseToken: row.LeaseToken,
		DeliveryState: result.state, DiscordMessageID: result.messageID, LastError: result.detail,
		NextAttemptAt: time.Now().Add(result.delay),
	})
	return err
}

func webhookTarget(raw string) (string, *url.URL) {
	target, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || target.Scheme != "https" || target.Host != "discord.com" || target.User != nil ||
		target.RawQuery != "" || target.Fragment != "" || target.RawPath != "" {
		return "", nil
	}
	path := strings.Split(strings.TrimSuffix(target.Path, "/"), "/")
	if len(path) == 6 && path[2] == "v10" {
		path = append(path[:2], path[3:]...)
	}
	if len(path) != 5 || path[1] != "api" || path[2] != "webhooks" || !discordID(path[3]) ||
		path[4] == "" || strings.ContainsAny(path[4], "?# ") {
		return "", nil
	}
	target.Path = "/api/v10/webhooks/" + path[3] + "/" + path[4]
	return path[3], target
}

type discordEmbed struct {
	Title       string `json:"title"`
	Description string `json:"description"`
	URL         string `json:"url,omitempty"`
}

type discordBody struct {
	AllowedMentions struct {
		Parse []string `json:"parse"`
	} `json:"allowed_mentions"`
	Embeds []discordEmbed `json:"embeds"`
}

func (w *DiscordWorker) send(ctx context.Context, claim discordClaim, marketingURL string) discordResult {
	row := claim.delivery
	var content pb.PlatformIssueContent
	if err := protojson.Unmarshal(row.Content, &content); err != nil {
		return discordResult{state: "failed", messageID: row.DiscordMessageID, detail: "Public issue update could not be decoded"}
	}
	body := discordBody{Embeds: []discordEmbed{issueEmbed(&content, claim.publicID, marketingURL, row.Withdrawal)}}
	body.AllowedMentions.Parse = []string{}
	raw, err := json.Marshal(body)
	if err != nil {
		return discordResult{state: "failed", messageID: row.DiscordMessageID, detail: "Discord message could not be rendered"}
	}
	method := http.MethodPost
	target := *claim.webhook
	if row.DiscordMessageID == "" {
		target.RawQuery = "wait=true"
	} else {
		method = http.MethodPatch
		target.Path += "/messages/" + row.DiscordMessageID
	}
	req, err := http.NewRequestWithContext(ctx, method, target.String(), bytes.NewReader(raw))
	if err != nil {
		return discordResult{state: "failed", messageID: row.DiscordMessageID, detail: "Discord request could not be built"}
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := w.HTTP.Do(req)
	switch {
	case err != nil:
		return uncertainOrRetry(row, "Discord request did not complete")
	case resp.StatusCode == http.StatusTooManyRequests:
		defer func() { _ = resp.Body.Close() }()
		return retryDiscord(row, "Discord rate limit", rateLimitDelay(resp))
	case resp.StatusCode == http.StatusRequestTimeout || resp.StatusCode >= 500:
		_ = resp.Body.Close()
		return uncertainOrRetry(row, fmt.Sprintf("Discord returned HTTP %d", resp.StatusCode))
	case resp.StatusCode < 200 || resp.StatusCode >= 300:
		_ = resp.Body.Close()
		return discordResult{state: "failed", messageID: row.DiscordMessageID, detail: fmt.Sprintf("Discord returned HTTP %d", resp.StatusCode)}
	}
	defer func() { _ = resp.Body.Close() }()
	if row.DiscordMessageID != "" {
		return discordResult{state: "published", messageID: row.DiscordMessageID}
	}
	var message struct {
		ID string `json:"id"`
	}
	if err = json.NewDecoder(io.LimitReader(resp.Body, 64<<10)).Decode(&message); err != nil || !discordID(message.ID) {
		return discordResult{state: "uncertain", detail: "Discord confirmed create without a usable message ID"}
	}
	return discordResult{state: "published", messageID: message.ID}
}

func uncertainOrRetry(row lookoutdb.LookoutPlatformIssueUpdate, detail string) discordResult {
	if row.DiscordMessageID == "" {
		return discordResult{state: "uncertain", detail: detail}
	}
	return retryDiscord(row, detail, 0)
}

func retryDiscord(row lookoutdb.LookoutPlatformIssueUpdate, detail string, delay time.Duration) discordResult {
	if row.Attempts >= 12 {
		return discordResult{state: "failed", messageID: row.DiscordMessageID, detail: detail}
	}
	backoff := min(5*time.Second*(1<<min(max(row.Attempts-1, 0), 8)), 10*time.Minute)
	return discordResult{state: "queued", messageID: row.DiscordMessageID, detail: detail, delay: max(backoff, delay)}
}

func rateLimitDelay(resp *http.Response) time.Duration {
	raw := resp.Header.Get("Retry-After")
	seconds, err := strconv.ParseFloat(raw, 64)
	if err != nil {
		var body struct {
			RetryAfter float64 `json:"retry_after"`
		}
		if json.NewDecoder(io.LimitReader(resp.Body, 4096)).Decode(&body) == nil {
			seconds = body.RetryAfter
		}
	}
	if seconds <= 0 || math.IsNaN(seconds) {
		return 0
	}
	return time.Duration(min(seconds, 86400) * float64(time.Second))
}

func issueEmbed(content *pb.PlatformIssueContent, publicID, baseURL string, withdrawal bool) discordEmbed {
	if withdrawal {
		return discordEmbed{Title: "Platform issue withdrawn", Description: "This announcement has been withdrawn."}
	}
	title := map[string]string{
		"investigating": "Investigating", "identified": "Identified", "monitoring": "Monitoring", "resolved": "Resolved",
	}[content.GetStatus()] + " · " + content.GetTitle()
	components := map[string]string{"ingest": "Live ingest", "playback": "Playback and delivery", "dvr": "DVR and recordings", "vod": "VOD", "api": "API and dashboard", "analytics": "Analytics"}
	regions := map[string]string{"global": "Global", "unknown": "Scope under investigation", "us": "US", "europe": "Europe", "asia_pacific": "Asia Pacific"}
	var description strings.Builder
	if content.GetKind() == "known_issue" {
		description.WriteString("Known issue\n\n")
	}
	description.WriteString(content.GetMessage())
	if content.GetImpactSummary() != content.GetMessage() {
		description.WriteString("\n\n" + content.GetImpactSummary())
	}
	for _, scope := range content.GetScope() {
		description.WriteString("\n" + components[scope.GetComponent()] + " · " + regions[scope.GetRegion()] + " · " + scope.GetImpact())
	}
	if workaround := content.GetWorkaround(); workaround != "" {
		description.WriteString("\n\n" + workaround)
	}
	for _, stamp := range []struct {
		label string
		value *timestamppb.Timestamp
	}{
		{"Affected from", content.GetAffectedFrom()},
		{"Affected until", content.GetAffectedTo()},
		{"Next update", content.GetNextUpdateAt()},
	} {
		if stamp.value != nil {
			description.WriteString("\n" + stamp.label + " " + stamp.value.AsTime().UTC().Format("2006-01-02 15:04 UTC"))
		}
	}
	embed := discordEmbed{Title: title, Description: limitDiscordText(description.String(), 4096)}
	if site, err := url.Parse(baseURL); err == nil && (site.Scheme == "https" || site.Scheme == "http") && site.Host != "" {
		embed.URL = strings.TrimRight(baseURL, "/") + "/status#issue-" + publicID
	}
	return embed
}

func limitDiscordText(text string, maxUnits int) string {
	for i, r := range text {
		maxUnits--
		if r > 0xFFFF {
			maxUnits--
		}
		if maxUnits < 0 {
			return text[:i]
		}
	}
	return text
}
