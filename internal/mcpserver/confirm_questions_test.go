package mcpserver

import (
	"testing"
	"time"
)

// TestOpenQuestionsExpireAndAreBounded (#221): a question's request state counts once, until it
// expires, and the server keeps at most maxOpenQuestions: a new one drops the oldest.
func TestOpenQuestionsExpireAndAreBounded(t *testing.T) {
	now := time.Unix(1_000_000, 0)
	q := &openQuestions{now: func() time.Time { return now }}
	a := q.add()
	if !q.take(a) || q.take(a) {
		t.Fatal("a question must count exactly once")
	}
	b := q.add()
	now = now.Add(questionTTL)
	if q.take(b) {
		t.Fatal("an expired question counted")
	}
	first := q.add()
	now = now.Add(time.Second)
	var last string
	for range maxOpenQuestions {
		last = q.add()
	}
	if n := len(q.m); n != maxOpenQuestions {
		t.Fatalf("%d open questions kept", n)
	}
	if q.take(first) {
		t.Fatal("the oldest question was kept beyond the bound")
	}
	if !q.take(last) {
		t.Fatal("the newest question was dropped")
	}
	if q.add() == q.add() {
		t.Fatal("two questions got the same nonce")
	}
}
