package reply

import (
	"context"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/2erTwo6/mebot/internal/config"
	"github.com/2erTwo6/mebot/internal/llm"
	"github.com/2erTwo6/mebot/internal/model"
	"github.com/2erTwo6/mebot/internal/prompt"
)

// judgeTimeout bounds one proactive-judge call. A slow judge must not hold the
// per-group queue for the full group model timeout.
const judgeTimeout = 30 * time.Second

// judgeRatingPattern matches a standalone 0-3 digit, so "2" and "评级：2级"
// parse while unrelated numbers such as "42" or "10" do not.
var judgeRatingPattern = regexp.MustCompile(`(^|[^0-9])([0-3])([^0-9]|$)`)

// SetProactiveJudge installs the dedicated model that rates a scenario before
// the group model is woken. A nil client keeps the pre-judge behavior so tests
// and partial setups still work.
func (e *Engine) SetProactiveJudge(client *llm.Client) {
	if e == nil {
		return
	}
	e.judge = client
}

// scenarioJudgeAllows sends the latest group transcript to the proactive judge
// and reports whether its 0-3 rating reaches the configured threshold. Failures
// fail closed: without a successful rating the situation is treated as not worth
// an unprompted message, because speaking on a broken judge is worse than
// staying silent. An unparseable answer is handled the same way.
func (w *groupWorker) scenarioJudgeAllows(ctx context.Context, t *model.Trigger) bool {
	e := w.engine
	if e == nil || e.judge == nil || e.cfg == nil || t == nil {
		return true
	}
	cfg := e.cfg.Groups.Proactive.Scenario.Judge
	limit := cfg.MaxMessages
	if limit <= 0 {
		limit = config.DefaultScenarioJudgeMessages
	}
	messages, err := w.loadJudgeTranscript(ctx, limit)
	if err != nil {
		e.log.Error("load scenario judge transcript", "group_id", w.groupID, "err", err)
		return true
	}
	if len(messages) == 0 {
		return true
	}
	quotes, err := w.loadJudgeQuotes(ctx, messages)
	if err != nil {
		e.log.Warn("load scenario judge quotes", "group_id", w.groupID, "err", err)
		quotes = nil
	}
	w.mu.Lock()
	groupName := w.groupName
	w.mu.Unlock()
	req := prompt.BuildProactiveJudge(messages, prompt.JudgeOptions{
		BotName:   e.cfg.BotName,
		BotQQ:     t.SelfID,
		Persona:   e.cfg.Persona,
		Criteria:  cfg.Criteria,
		GroupName: groupName,
		GroupID:   w.groupID,
		Quotes:    quotes,
	})
	if len(req) == 0 {
		return true
	}
	callCtx, cancel := context.WithTimeout(ctx, judgeTimeout)
	defer cancel()
	resp, err := e.judge.Complete(callCtx, llm.Request{Messages: req})
	if err != nil {
		e.log.Warn("scenario judge failed", "group_id", w.groupID, "err", err)
		return false
	}
	rating, err := parseJudgeRating(resp.Content)
	if err != nil {
		e.log.Warn("scenario judge returned no rating", "group_id", w.groupID,
			"content", truncateLog(resp.Content, 120), "err", err)
		return false
	}
	threshold := cfg.Threshold
	e.log.Debug("scenario judge rated", "group_id", w.groupID,
		"rating", rating, "threshold", threshold, "messages", len(messages))
	return rating >= threshold
}

// loadJudgeTranscript returns at most limit of the newest group messages. The
// ephemeral amnesia context is judged when it is active, matching what the
// group model itself would see.
func (w *groupWorker) loadJudgeTranscript(ctx context.Context, limit int) ([]model.Message, error) {
	if messages, _, active := w.engine.AmnesiaSnapshot(w.sessionID); active {
		if len(messages) > limit {
			messages = messages[len(messages)-limit:]
		}
		return append([]model.Message(nil), messages...), nil
	}
	maxID, err := w.engine.store.MaxMessageID(ctx, w.sessionID)
	if err != nil || maxID == 0 {
		return nil, err
	}
	return w.engine.store.ListMessagesUpTo(ctx, w.sessionID, maxID, limit)
}

// loadJudgeQuotes resolves the quoted message ids of the transcript. Without
// this map the judge cannot tell "[引用]" to the bot apart from a reply to
// another member, which is exactly the difference between 2 and 1.
func (w *groupWorker) loadJudgeQuotes(ctx context.Context, messages []model.Message) (map[int64]model.Message, error) {
	ids := make([]int64, 0, 4)
	seen := make(map[int64]bool)
	for _, m := range messages {
		for _, p := range m.Parts {
			if p.Type != model.PartReply || p.MessageID == 0 || seen[p.MessageID] {
				continue
			}
			seen[p.MessageID] = true
			ids = append(ids, p.MessageID)
		}
	}
	if len(ids) == 0 {
		return nil, nil
	}
	return w.engine.store.ListMessagesByPlatformIDs(ctx, w.sessionID, ids)
}

// parseJudgeRating extracts one 0-3 rating from the judge response. The prompt
// asks for a bare digit, but accepting the first digit in range tolerates
// harmless wrappers such as "评级：2".
func parseJudgeRating(text string) (int, error) {
	trimmed := strings.TrimSpace(text)
	if trimmed == "" {
		return 0, fmt.Errorf("empty judge response")
	}
	match := judgeRatingPattern.FindStringSubmatch(trimmed)
	if match == nil {
		return 0, fmt.Errorf("no 0-3 rating found")
	}
	return int(match[2][0] - '0'), nil
}

func truncateLog(s string, n int) string {
	s = strings.TrimSpace(s)
	if len(s) <= n {
		return s
	}
	return s[:n] + "..."
}
