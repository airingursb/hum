package api

import (
	"encoding/json"
	"fmt"

	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/core"
)

// secretReply marks a create whose reply carries a secret shown once
// (POST /keys, POST /webhooks; D40). The idempotency record keeps stored(result),
// the reply without the secret, so idempotency_keys never holds a usable
// secret (D4, D38). A replay of that stored 2xx reply answers
// 409 SECRET_NOT_REPLAYABLE built by replay from the stored body, instead of
// the original 201.
type secretReply struct {
	// stored renders the wire value kept in the idempotency record.
	stored func(result any) (any, error)
	// replay turns the stored 2xx body into the error a replay answers.
	replay func(storedBody []byte) error
}

// storedKey is what POST /keys keeps for replay: the issued key, no secret.
type storedKey struct {
	Key wireKey `json:"key"`
}

// storedWebhook is what POST /webhooks keeps for replay: no signing secret.
type storedWebhook struct {
	Webhook wireWebhook `json:"webhook"`
}

var keySecretReply = &secretReply{
	stored: wireAs(func(k core.IssuedKey) any { return storedKey{Key: toKey(k.Info)} }),
	replay: func(b []byte) error {
		var v struct {
			Key struct {
				KeyID string `json:"key_id"`
			} `json:"key"`
		}
		if err := json.Unmarshal(b, &v); err != nil || v.Key.KeyID == "" {
			return &core.Error{Code: apierr.Internal, Message: "internal error", Cause: fmt.Errorf("stored key reply has no key id: %v", err)}
		}
		id := v.Key.KeyID
		return &core.Error{
			Code:    apierr.SecretNotReplayable,
			Message: "key " + id + " was already issued for this Idempotency-Key; its secret is shown only once",
			Next:    []string{"hum key revoke " + id, "hum key create --paths <prefix> --ops <ops>  # again, with a new idempotency key"},
			Details: map[string]any{"key_id": id},
		}
	},
}

var webhookSecretReply = &secretReply{
	stored: wireAs(func(r CreatedWebhook) any { return storedWebhook{Webhook: toWebhook(r.Webhook)} }),
	replay: func(b []byte) error {
		var v struct {
			Webhook struct {
				HookID string `json:"hook_id"`
			} `json:"webhook"`
		}
		if err := json.Unmarshal(b, &v); err != nil || v.Webhook.HookID == "" {
			return &core.Error{Code: apierr.Internal, Message: "internal error", Cause: fmt.Errorf("stored webhook reply has no hook id: %v", err)}
		}
		id := v.Webhook.HookID
		return &core.Error{
			Code:    apierr.SecretNotReplayable,
			Message: "webhook " + id + " was already registered for this Idempotency-Key; its signing secret is shown only once",
			Next:    []string{"hum webhook rm " + id, "hum webhook add <url>  # again, with a new idempotency key"},
			Details: map[string]any{"webhook_id": id},
		}
	},
}
