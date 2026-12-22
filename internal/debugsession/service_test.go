package debugsession

import (
	"context"
	"testing"
)

func TestIdentityContext(t *testing.T) {
	if got := RequestIdentity(context.Background()); got != (Identity{}) {
		t.Fatalf("empty context identity = %+v, want zero", got)
	}
	ctx := WithIdentity(context.Background(), "client-1", "req-42")
	got := RequestIdentity(ctx)
	if got.ClientID != "client-1" || got.RequestID != "req-42" {
		t.Fatalf("RequestIdentity = %+v, want client-1/req-42", got)
	}
}
