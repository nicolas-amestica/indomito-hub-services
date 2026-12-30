package persistence

import (
	"context"
	"testing"
	"time"

	"ind-hub-api-gox-sls-pri-gh/libs/privacy"
)

func TestResolveAckGateway(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC()
	ref := func() privacy.Ref { return privacy.NewCorrelation().ID() }
	resource, grantRef := ref(), ref()
	session := ackPostSession{
		ID: ref(), Actor: ref(), Channel: ref(), Version: 2, Permission: "ACK_DELIVERY",
		ValidFrom: now.Add(-time.Hour), ExpiresAt: now.Add(time.Hour),
	}
	grant := ackGatewayGrant{
		RouteKey: AckRoute, Status: "ACTIVE", Resource: resource,
		Session: session.ID, Actor: session.Actor, Channel: session.Channel, SessionVersion: session.Version,
		Generation: 3, ExpiresAt: now.Add(time.Minute),
	}
	for _, tc := range []struct {
		name   string
		change func(*ackGatewayGrant, *ackPostSession)
		want   privacy.Code
	}{
		{name: "bound"},
		{name: "different route", change: func(g *ackGatewayGrant, _ *ackPostSession) { g.RouteKey = "POST /other" }, want: privacy.Unauthorized},
		{name: "different resource", change: func(g *ackGatewayGrant, _ *ackPostSession) { g.Resource = ref() }, want: privacy.Unauthorized},
		{name: "different session", change: func(g *ackGatewayGrant, _ *ackPostSession) { g.Session = ref() }, want: privacy.Unauthorized},
		{name: "different actor", change: func(g *ackGatewayGrant, _ *ackPostSession) { g.Actor = ref() }, want: privacy.Unauthorized},
		{name: "different channel", change: func(g *ackGatewayGrant, _ *ackPostSession) { g.Channel = ref() }, want: privacy.Unauthorized},
		{name: "different session version", change: func(_ *ackGatewayGrant, s *ackPostSession) { s.Version++ }, want: privacy.Unauthorized},
		{name: "expired grant", change: func(g *ackGatewayGrant, _ *ackPostSession) { g.ExpiresAt = now }, want: privacy.Unauthorized},
		{name: "expired session", change: func(_ *ackGatewayGrant, s *ackPostSession) { s.ExpiresAt = now }, want: privacy.TokenExpired},
		{name: "revoked grant", change: func(g *ackGatewayGrant, _ *ackPostSession) { g.Status = "REVOKED" }, want: privacy.Unauthorized},
		{name: "revoked session", change: func(_ *ackGatewayGrant, s *ackPostSession) { s.Revoked = true }, want: privacy.Unauthorized},
		{name: "different permission", change: func(_ *ackGatewayGrant, s *ackPostSession) { s.Permission = "READ" }, want: privacy.Forbidden},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g, s := grant, session
			if tc.change != nil {
				tc.change(&g, &s)
			}
			grantKey, sessionKey := ackGrantKey(grantRef), key("DELIVERY_SESSION", string(s.ID))
			grantRow, sessionRow := deliveryRow(t, grantKey, g), deliveryRow(t, sessionKey, s)
			client := &gatewaySnapshotClient{locate: func(primary item) item {
				switch {
				case sameAckKey(primary, grantKey):
					return grantRow
				case sameAckKey(primary, sessionKey):
					return sessionRow
				default:
					return nil
				}
			}}
			store, err := NewDynamoDBWithTransitionTime(client, "synthetic", func(context.Context) (time.Time, time.Time, error) {
				return now, now, nil
			})
			if err != nil {
				t.Fatal(err)
			}
			event := gatewayGrantEvent("POST", "/synthetic", AckRoute, grantRef)
			event.PathParameters = map[string]string{"id": string(resource), "generation": "999"}
			event.Headers = map[string]string{"X-Actor": string(ref()), "X-Invocation-Id": "forged"}
			ingress, err := store.ResolveAckGateway(ctx, ackTestRuntimeID, event)
			if tc.want != "" {
				if err != tc.want {
					t.Fatalf("expected %s, got %v", tc.want, err)
				}
				return
			}
			if err != nil || ingress.Session != session.ID || ingress.Actor != session.Actor ||
				ingress.Channel != session.Channel || ingress.Generation != grant.Generation ||
				ingress.Invocation != AckInvocationRef(ackTestRuntimeID) || ingress.Grant != grantRef ||
				ingress.GrantSnapshot != ackPostHash([]byte(text(grantRow, "payload"))) {
				t.Fatal("trusted bindings were not propagated")
			}
		})
	}
}

func TestResolveAckGatewayExpiredGrantAuthority(t *testing.T) {
	for _, channel := range []string{"ordinary", "neutral"} {
		for _, scenario := range []string{"expired authority", "live authority", "stale generation", "missing authority"} {
			t.Run(channel+"/"+scenario, func(t *testing.T) {
				neutral := channel == "neutral"
				f := newDeliveryFixture(t, "NONE", neutral, 0)
				var active activeDelivery
				var delivery privateDelivery
				if !decodeDeliveryPayload(text(f.active, "payload"), maxDeliveryPayload, &active) ||
					!decodeDeliveryPayload(text(f.delivery, "payload"), maxDeliveryPayload, &delivery) {
					t.Fatal("fixture de entrega inválido")
				}
				now := f.now.Add(time.Hour)
				session := ackPostSession{
					ID: privacy.NewCorrelation().ID(), Actor: active.Recipient, Channel: delivery.Channel, Version: 1,
					Permission: "ACK_DELIVERY", ValidFrom: f.now, ExpiresAt: now.Add(time.Hour),
				}
				if neutral {
					session.Binding = active.deliveryIdentity
				}
				grant := ackGatewayGrant{
					RouteKey: AckRoute, Status: "ACTIVE", Resource: active.RequestID, Session: session.ID,
					Actor: session.Actor, Channel: session.Channel, SessionVersion: session.Version,
					Generation: active.Generation, ExpiresAt: now,
				}
				want := privacy.Unauthorized
				switch scenario {
				case "expired authority":
					want = privacy.NotFound
				case "live authority":
					now = now.Add(-time.Minute)
					grant.ExpiresAt = now
				case "stale generation":
					grant.Generation++
				case "missing authority":
					delete(f.rows, deliveryRowIndex(f.authority))
				}
				ref := privacy.NewCorrelation().ID()
				grantRow := deliveryRow(t, ackGrantKey(ref), grant)
				sessionRow := deliveryRow(t, key("DELIVERY_SESSION", string(session.ID)), session)
				f.rows[deliveryRowIndex(grantRow)] = grantRow
				f.rows[deliveryRowIndex(sessionRow)] = sessionRow
				client := &gatewaySnapshotClient{locate: func(primary item) item { return f.rows[deliveryRowIndex(primary)] }}
				store, err := NewDynamoDBWithTransitionTime(client, "synthetic", func(context.Context) (time.Time, time.Time, error) {
					return now, now, nil
				})
				if err != nil {
					t.Fatal(err)
				}
				event := gatewayGrantEvent("POST", "/synthetic", AckRoute, ref)
				event.PathParameters = map[string]string{"id": string(active.RequestID)}
				if _, err := store.ResolveAckGateway(context.Background(), ackTestRuntimeID, event); err != want {
					t.Fatalf("esperado %v, obtenido %v", want, err)
				}
			})
		}
	}
}
