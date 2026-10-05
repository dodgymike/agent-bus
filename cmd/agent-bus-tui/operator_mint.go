package main

// mintVia adapts *client.Operator to the operator view's opMintFunc. It is a
// thin shell over client.(*Operator).MintInvite (INVMINT-4): no request is
// built here (invariant 7), and the idempotency key is the one the view
// chose, so a retry of an unanswered request repeats it (invariant 10).
//
// The blob is client.Invite marshalled as JSON: exactly the fields
// `agent-busctl enrol --invite-file` reads (client.ParseInvite), the same
// encoding `agent-bus operator invite mint -out` writes those fields in.

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/dodgymike/agent-bus/client"
)

func mintVia(op *client.Operator) opMintFunc {
	if op == nil {
		return nil
	}
	return func(ctx context.Context, label string, ttl time.Duration, idemKey string) (opMintResult, error) {
		m, err := op.MintInvite(ctx, client.OperatorInviteMintOptions{Label: label, TTL: ttl, IdempotencyKey: idemKey})
		if err != nil {
			return opMintResult{}, err
		}
		res := opMintResult{
			inviteID:          m.InviteID,
			expiresAt:         m.ExpiresAt.UTC().Format(time.RFC3339),
			secretUnavailable: m.SecretUnavailable,
		}
		if inv := m.Invite(); inv != nil && !m.SecretUnavailable {
			blob, err := json.Marshal(inv)
			if err != nil {
				// The marshal error is not shown: nothing about it is useful,
				// and the value it failed on holds the secret.
				return opMintResult{}, errors.New("the bus minted invite " + m.InviteID +
					" but its blob could not be encoded; revoke it and mint again")
			}
			res.blob = blob
		}
		return res, nil
	}
}
