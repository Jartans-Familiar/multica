package handler

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/multica-ai/multica/server/internal/util"
)

// replayFixture is an agent with a live task, which is the identity the replay
// guard applies to: resolveActor only returns "agent" for a request carrying a
// matching X-Agent-ID / X-Task-ID pair.
type replayFixture struct {
	agentID string
	taskID  string
	issueID string
}

func newReplayFixture(t *testing.T, name string) replayFixture {
	t.Helper()
	ctx := context.Background()

	agentID := createHandlerTestAgent(t, name, nil)
	issueID := createTestIssue(t, name+" fixture", "todo", "medium")

	// An assignment-triggered task (no trigger_comment_id) so the reply-parent
	// guard above the replay guard imposes nothing on what these posts may do.
	var taskID string
	if err := testPool.QueryRow(ctx, `
		INSERT INTO agent_task_queue (agent_id, runtime_id, status, priority, issue_id)
		VALUES ($1, $2, 'running', 0, $3)
		RETURNING id
	`, agentID, handlerTestRuntimeID(t), issueID).Scan(&taskID); err != nil {
		t.Fatalf("create agent task: %v", err)
	}

	t.Cleanup(func() {
		testPool.Exec(context.Background(), `DELETE FROM agent_task_queue WHERE issue_id = $1`, issueID)
		deleteTestIssue(t, issueID)
	})
	return replayFixture{agentID: agentID, taskID: taskID, issueID: issueID}
}

// post issues one POST /api/issues/{id}/comments in the fixture agent's
// identity and returns the recorder, so a test can read status and headers as
// well as the body.
func (f replayFixture) post(t *testing.T, body map[string]any) *httptest.ResponseRecorder {
	t.Helper()
	w := httptest.NewRecorder()
	r := newRequest("POST", "/api/issues/"+f.issueID+"/comments", body)
	r.Header.Set("X-Agent-ID", f.agentID)
	r.Header.Set("X-Task-ID", f.taskID)
	r = withURLParam(r, "id", f.issueID)
	testHandler.CreateComment(w, r)
	return w
}

func (f replayFixture) commentCount(t *testing.T) int {
	t.Helper()
	var n int
	if err := testPool.QueryRow(context.Background(),
		`SELECT count(*) FROM comment WHERE issue_id = $1`, f.issueID).Scan(&n); err != nil {
		t.Fatalf("count comments: %v", err)
	}
	return n
}

func decodeComment(t *testing.T, w *httptest.ResponseRecorder) CommentResponse {
	t.Helper()
	var got CommentResponse
	if err := json.NewDecoder(w.Body).Decode(&got); err != nil {
		t.Fatalf("decode comment response: %v", err)
	}
	return got
}

// ageComment backdates a comment so a follow-up post falls outside the replay
// window without the test having to wait it out.
func ageComment(t *testing.T, commentID, interval string) {
	t.Helper()
	if _, err := testPool.Exec(context.Background(),
		`UPDATE comment SET created_at = created_at - $2::interval WHERE id = $1`,
		commentID, interval); err != nil {
		t.Fatalf("age comment: %v", err)
	}
}

// TestCreateComment_AgentRetryWithinWindowReturnsOriginal pins the fix for the
// duplicate-comment class GH #5388 exposed one instance of.
//
// An agent whose POST committed server-side but whose response was lost reads
// the CLI's "Please try again later" and re-runs the identical `comment add`.
// That second call must resolve to the comment that already exists — 200, same
// id, one row — not a byte-identical twin.
func TestCreateComment_AgentRetryWithinWindowReturnsOriginal(t *testing.T) {
	if testHandler == nil || testPool == nil {
		t.Skip("database not available")
	}

	fx := newReplayFixture(t, "replay-guard-retry")
	body := map[string]any{"content": "diagnosis posted once, delivered twice"}

	first := fx.post(t, body)
	if first.Code != http.StatusCreated {
		t.Fatalf("first post: expected 201, got %d: %s", first.Code, first.Body.String())
	}
	original := decodeComment(t, first)
	if original.AuthorType != "agent" {
		t.Fatalf("fixture did not post as an agent: author_type = %q", original.AuthorType)
	}
	if got := first.Header().Get(idempotentReplayedHeader); got != "" {
		t.Fatalf("first post must not be flagged as a replay, got %q", got)
	}

	retry := fx.post(t, body)
	if retry.Code != http.StatusOK {
		t.Fatalf("retry: expected 200 replay, got %d: %s", retry.Code, retry.Body.String())
	}
	if got := retry.Header().Get(idempotentReplayedHeader); got != "true" {
		t.Fatalf("retry: expected %s: true, got %q", idempotentReplayedHeader, got)
	}
	if replayed := decodeComment(t, retry); replayed.ID != original.ID {
		t.Fatalf("retry returned a different comment: %s vs original %s", replayed.ID, original.ID)
	}
	if n := fx.commentCount(t); n != 1 {
		t.Fatalf("expected 1 stored comment after the retry, got %d", n)
	}
}

// TestCreateComment_AgentRetryOutsideWindowCreatesNewComment keeps the guard
// from becoming a permanent ban on repeating yourself: past the replay window
// the same text is a new comment again.
func TestCreateComment_AgentRetryOutsideWindowCreatesNewComment(t *testing.T) {
	if testHandler == nil || testPool == nil {
		t.Skip("database not available")
	}

	fx := newReplayFixture(t, "replay-guard-window")
	body := map[string]any{"content": "still no update"}

	first := fx.post(t, body)
	if first.Code != http.StatusCreated {
		t.Fatalf("first post: expected 201, got %d: %s", first.Code, first.Body.String())
	}
	ageComment(t, decodeComment(t, first).ID, "1 hour")

	again := fx.post(t, body)
	if again.Code != http.StatusCreated {
		t.Fatalf("post outside window: expected 201, got %d: %s", again.Code, again.Body.String())
	}
	if n := fx.commentCount(t); n != 2 {
		t.Fatalf("expected 2 stored comments outside the window, got %d", n)
	}
}

// TestCreateComment_ReplayGuardDiscriminatesOnContentAndParent checks the guard
// only collapses posts that are the same logical write. Different text is a
// different comment; the same text under a different parent is a different
// comment; and a top-level post is matched against other top-level posts (NULL
// parent), which `parent_id = NULL` in SQL would never do.
func TestCreateComment_ReplayGuardDiscriminatesOnContentAndParent(t *testing.T) {
	if testHandler == nil || testPool == nil {
		t.Skip("database not available")
	}

	fx := newReplayFixture(t, "replay-guard-discrimination")
	root := decodeComment(t, fx.post(t, map[string]any{"content": "thread root"}))

	const shared = "ack"
	if reply := fx.post(t, map[string]any{"content": shared, "parent_id": root.ID}); reply.Code != http.StatusCreated {
		t.Fatalf("reply: expected 201, got %d: %s", reply.Code, reply.Body.String())
	}
	// Same text, no parent — a top-level comment is not a replay of a reply.
	if topLevel := fx.post(t, map[string]any{"content": shared}); topLevel.Code != http.StatusCreated {
		t.Fatalf("top-level with the reply's text: expected 201, got %d: %s", topLevel.Code, topLevel.Body.String())
	}
	// Different text under the same parent is likewise its own comment.
	if other := fx.post(t, map[string]any{"content": "ack, working on it", "parent_id": root.ID}); other.Code != http.StatusCreated {
		t.Fatalf("different content: expected 201, got %d: %s", other.Code, other.Body.String())
	}
	if n := fx.commentCount(t); n != 4 {
		t.Fatalf("expected 4 distinct comments, got %d", n)
	}

	// The top-level repeat IS a replay of the top-level original — the case a
	// plain equality test on parent_id would silently miss.
	repeat := fx.post(t, map[string]any{"content": shared})
	if repeat.Code != http.StatusOK {
		t.Fatalf("top-level repeat: expected 200 replay, got %d: %s", repeat.Code, repeat.Body.String())
	}
	if n := fx.commentCount(t); n != 4 {
		t.Fatalf("top-level repeat must not add a row, got %d comments", n)
	}
}

// TestCreateComment_MemberRepeatIsNotDeduped is the deliberate limit of the
// guard. Re-posting the same @mention to re-trigger an agent after fixing what
// blocked it is a real thing a person does, so a member's identical repeat
// stays a new comment with its own triggers.
func TestCreateComment_MemberRepeatIsNotDeduped(t *testing.T) {
	if testHandler == nil || testPool == nil {
		t.Skip("database not available")
	}

	issueID := createTestIssue(t, "member repeat fixture", "todo", "medium")
	t.Cleanup(func() { deleteTestIssue(t, issueID) })

	post := func() *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		r := newRequest("POST", "/api/issues/"+issueID+"/comments", map[string]any{"content": "any update?"})
		r = withURLParam(r, "id", issueID)
		testHandler.CreateComment(w, r)
		return w
	}

	if first := post(); first.Code != http.StatusCreated {
		t.Fatalf("first member post: expected 201, got %d: %s", first.Code, first.Body.String())
	}
	second := post()
	if second.Code != http.StatusCreated {
		t.Fatalf("member repeat: expected 201, got %d: %s", second.Code, second.Body.String())
	}

	var n int
	if err := testPool.QueryRow(context.Background(),
		`SELECT count(*) FROM comment WHERE issue_id = $1`, issueID).Scan(&n); err != nil {
		t.Fatalf("count comments: %v", err)
	}
	if n != 2 {
		t.Fatalf("expected both member comments to persist, got %d", n)
	}
}

// TestCreateComment_AgentRetryDoesNotEnqueueSecondAgentTask is the cost this
// guard exists for. A duplicate comment that @mentions an agent enqueues a
// second paid run off a comment nobody meant to post twice — observed three
// times across separate issues before this fix. The replay must leave the queue
// exactly as the original did.
func TestCreateComment_AgentRetryDoesNotEnqueueSecondAgentTask(t *testing.T) {
	if testHandler == nil || testPool == nil {
		t.Skip("database not available")
	}
	ctx := context.Background()

	fx := newReplayFixture(t, "replay-guard-mention-author")
	target := createHandlerTestAgent(t, "replay-guard-mention-target", nil)
	body := map[string]any{
		"content": "[@Agent](mention://agent/" + target + ") please pick this up",
	}

	queued := func() int {
		t.Helper()
		var n int
		if err := testPool.QueryRow(ctx,
			`SELECT count(*) FROM agent_task_queue WHERE issue_id = $1 AND agent_id = $2`,
			fx.issueID, util.MustParseUUID(target)).Scan(&n); err != nil {
			t.Fatalf("count queued tasks: %v", err)
		}
		return n
	}

	if first := fx.post(t, body); first.Code != http.StatusCreated {
		t.Fatalf("first mention post: expected 201, got %d: %s", first.Code, first.Body.String())
	}
	afterFirst := queued()
	if afterFirst == 0 {
		t.Fatal("mention did not enqueue a task; the guard has nothing to prove here")
	}

	retry := fx.post(t, body)
	if retry.Code != http.StatusOK {
		t.Fatalf("mention retry: expected 200 replay, got %d: %s", retry.Code, retry.Body.String())
	}
	if got := queued(); got != afterFirst {
		t.Fatalf("retry enqueued extra agent work: %d tasks after the retry vs %d after the original", got, afterFirst)
	}
	if n := fx.commentCount(t); n != 1 {
		t.Fatalf("expected 1 stored comment, got %d", n)
	}
}
