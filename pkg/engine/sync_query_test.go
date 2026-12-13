package engine

import (
	"context"
	"errors"

	"github.com/liuy/gbot/pkg/types"
)

// syncQuery runs the agentic loop in the caller's goroutine — the test-only
// successor of the removed public synchronous query entry point. Production
// code must use Query and wait for EventQueryEnd on the dispatcher.
func (e *Engine) syncQuery(ctx context.Context, userMessage string, systemPrompt string) QueryResult {
	ctx, cancel := context.WithCancel(ctx)
	token := e.beginQuery(cancel)
	if token == 0 {
		cancel()
		return QueryResult{Error: errors.New("engine: query on closed engine")}
	}
	defer e.endQuery(token)
	defer cancel()
	result := e.queryLoop(ctx, userMessage, systemPrompt)
	result.Reply = lastAssistantText(result.Messages)
	return result
}

// syncQueryWithContent is syncQuery for pre-assembled content blocks — the
// test-only successor of the removed public synchronous content-block query.
func (e *Engine) syncQueryWithContent(ctx context.Context, content []types.ContentBlock, systemPrompt string) QueryResult {
	ctx, cancel := context.WithCancel(ctx)
	token := e.beginQuery(cancel)
	if token == 0 {
		cancel()
		return QueryResult{Error: errors.New("engine: query on closed engine")}
	}
	defer e.endQuery(token)
	defer cancel()
	result := e.queryLoopWithContent(ctx, content, systemPrompt)
	result.Reply = lastAssistantText(result.Messages)
	return result
}
