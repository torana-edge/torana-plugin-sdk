package sdktest

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	sdk "github.com/torana-edge/torana-plugin-sdk"
	pbv1 "github.com/torana-edge/torana-plugin-sdk/pb/v1"
)

func TestRequestExecutionIdentityAcrossHooks(t *testing.T) {
	Reset()
	defer Reset()
	h := New(t).SetConversationID("first")
	first := h.NewRequest()
	h.SetConversationID("second")
	second := h.NewRequest()
	h.SetConversationID("")

	wantID, wantConversation := first.requestID, "first"
	check := func(ctx context.Context) error {
		info := sdk.Execution(ctx)
		if sdk.RequestID(ctx) != wantID || info == nil || info.GetConversationId() != wantConversation {
			return fmt.Errorf("got request %d, execution %v, want request %d, conversation %q", sdk.RequestID(ctx), info, wantID, wantConversation)
		}
		return nil
	}
	sdk.OnBeforeRequest(func(ctx context.Context, _ *pbv1.ChatRequest) (sdk.RequestResult, error) {
		return sdk.PassRequest(), check(ctx)
	})
	sdk.OnStreamChunk(func(ctx context.Context, _ *pbv1.StreamEvent) (sdk.StreamResult, error) {
		return sdk.PassEvent(), check(ctx)
	})
	sdk.OnAfterResponse(func(ctx context.Context, _ *pbv1.ChatResponse, _ bool) (sdk.ResponseResult, error) {
		return sdk.PassResponse(), check(ctx)
	})
	sdk.OnHTTPRequest(func(ctx context.Context, _ *pbv1.HttpRequest) (sdk.HTTPResult, error) {
		return sdk.PassHTTP(), check(ctx)
	})
	sdk.OnTick(func(ctx context.Context, _ *pbv1.TickRequest) (sdk.TickResult, error) {
		return sdk.TickIdle(), check(ctx)
	})
	if err := first.BeforeRequest(&pbv1.ChatRequest{}).Err; err != nil {
		t.Error(err)
	}
	if err := first.StreamChunk(&pbv1.StreamEvent{Event: &pbv1.StreamEvent_TextDelta{TextDelta: "hi"}}).Err; err != nil {
		t.Error(err)
	}
	if err := first.AfterResponse(&pbv1.ChatResponse{}, false).Err; err != nil {
		t.Error(err)
	}
	wantID, wantConversation = second.requestID, "second"
	if err := second.AfterResponse(&pbv1.ChatResponse{}, true).Err; err != nil {
		t.Error(err)
	}
	if err := second.HTTPRequest(&pbv1.HttpRequest{Method: "GET", Path: "/"}).Err; err != nil {
		t.Error(err)
	}
	if err := second.Tick(&pbv1.TickRequest{}).Err; err != nil {
		t.Error(err)
	}
}

func TestAfterResponseWithoutConversationIdentity(t *testing.T) {
	Reset()
	defer Reset()
	sdk.OnAfterResponse(func(ctx context.Context, _ *pbv1.ChatResponse, _ bool) (sdk.ResponseResult, error) {
		if info := sdk.Execution(ctx); info == nil || info.ConversationId != nil {
			t.Errorf("expected execution with no conversation identity, got %v", info)
		}
		return sdk.PassResponse(), nil
	})
	if err := New(t).SetConversationID("").AfterResponse(&pbv1.ChatResponse{}, true).Err; err != nil {
		t.Fatal(err)
	}
}

func TestRequestMetadataIsScopedToExplicitRequest(t *testing.T) {
	h := New(t)
	first := h.NewRequest()
	second := h.NewRequest()
	first.with(func() {
		if err := sdk.MetaSet("key", "first"); err != nil {
			t.Fatalf("MetaSet: err=%v", err)
		}
	})
	first.with(func() {
		got, found, err := sdk.MetaGet("key")
		if err != nil || !found || got != "first" {
			t.Fatalf("same request lost metadata: got=%q found=%v err=%v", got, found, err)
		}
	})
	second.with(func() {
		_, found, err := sdk.MetaGet("key")
		if err != nil || found {
			t.Fatalf("metadata leaked into a new request: err=%v found=%v", err, found)
		}
	})
}

func TestConcurrentRequestsRetainMetadataOwnership(t *testing.T) {
	h := New(t)
	first := h.NewRequest()
	second := h.NewRequest()
	first.meta["seed"] = "first"
	second.meta["seed"] = "second"

	firstEntered := make(chan struct{})
	secondAttempted := make(chan struct{})
	secondEntered := make(chan struct{})
	releaseFirst := make(chan struct{})
	errCh := make(chan error, 2)
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		first.with(func() {
			close(firstEntered)
			<-releaseFirst
			if err := sdk.MetaSet("write", "first"); err != nil {
				errCh <- fmt.Errorf("first MetaSet: err=%v", err)
			}
		})
	}()
	<-firstEntered
	go func() {
		defer wg.Done()
		close(secondAttempted)
		second.with(func() {
			close(secondEntered)
			if err := sdk.MetaSet("write", "second"); err != nil {
				errCh <- fmt.Errorf("second MetaSet: err=%v", err)
			}
		})
	}()
	<-secondAttempted

	enteredTooSoon := false
	select {
	case <-secondEntered:
		enteredTooSoon = true
	case <-time.After(50 * time.Millisecond):
	}
	close(releaseFirst)
	wg.Wait()
	if enteredTooSoon {
		t.Fatal("second request entered while the first request owned the harness scope")
	}
	close(errCh)
	for err := range errCh {
		t.Error(err)
	}
	if got := first.meta; got["seed"] != "first" || got["write"] != "first" {
		t.Fatalf("first request metadata ownership crossed: %v", got)
	}
	if got := second.meta; got["seed"] != "second" || got["write"] != "second" {
		t.Fatalf("second request metadata ownership crossed: %v", got)
	}
}

func TestRequestScopeRestoresHarnessAfterPanic(t *testing.T) {
	h := New(t)
	h.meta["harness"] = "original"
	panicking := h.NewRequest()
	panicking.meta["seed"] = "panicking"

	func() {
		defer func() {
			if recovered := recover(); recovered != "boom" {
				t.Fatalf("recovered = %v, want boom", recovered)
			}
		}()
		panicking.with(func() {
			if err := sdk.MetaSet("write", "before-panic"); err != nil {
				t.Fatalf("MetaSet: err=%v", err)
			}
			panic("boom")
		})
	}()

	if got := panicking.meta; got["seed"] != "panicking" || got["write"] != "before-panic" {
		t.Fatalf("panicking request metadata was not captured: %v", got)
	}
	if got := h.meta; len(got) != 1 || got["harness"] != "original" {
		t.Fatalf("harness metadata was not restored after panic: %v", got)
	}

	next := h.NewRequest()
	next.meta["seed"] = "next"
	next.with(func() {
		got, found, err := sdk.MetaGet("seed")
		if err != nil || !found || got != "next" {
			t.Fatalf("next request after panic: got=%q found=%v err=%v", got, found, err)
		}
	})
}
