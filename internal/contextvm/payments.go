package contextvm

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"fiatjaf.com/nostr"
)

func (s *Server) awaitTransparentPaymentAndFulfill(
	ev nostr.Event,
	rpcReq jsonRPCRequest,
	toolName string,
	args map[string]any,
	paymentHash string,
	encrypted bool,
) {
	defer func() {
		<-s.watcherSem
		s.activeWatchers.Delete(ev.PubKey.Hex())
	}()

	pollCtx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	ticker := time.NewTicker(3 * time.Second)
	defer ticker.Stop()

	for {
		select {
		case <-pollCtx.Done():
			return
		case <-ticker.C:
			st, err := s.l402.CheckOrPollSettlement(pollCtx, paymentHash)
			if err == nil && st.Settled {
				// Atomically consume so this invoice cannot also be redeemed via explicit_gating or HTTP L402
				if s.db != nil {
					tag, cErr := s.db.Exec(pollCtx, `
						UPDATE public.payment_challenges
						SET status = 'consumed', consumed_at = NOW()
						WHERE payment_hash = $1 AND status = 'settled'`, paymentHash)
					if cErr != nil || tag.RowsAffected() == 0 {
						return
					}
				}
				s.sendResponse(ev.PubKey, ev.ID.Hex(), encrypted, nil, map[string]any{
					"method": "notifications/payment_accepted",
					"params": map[string]any{"payment_hash": paymentHash, "pmi": "bitcoin-lightning-bolt11"},
				})
				resObj, execErr := s.executeTool(pollCtx, ev.PubKey.Hex(), toolName, args, paymentHash)
				if execErr == nil {
					textOut, _ := json.Marshal(resObj)
					s.sendResponse(ev.PubKey, ev.ID.Hex(), encrypted, nil, map[string]any{
						"jsonrpc": "2.0",
						"id":      rpcReq.ID,
						"result": map[string]any{
							"content": []map[string]any{{"type": "text", "text": string(textOut)}},
						},
					})
				} else {
					s.sendResponse(ev.PubKey, ev.ID.Hex(), encrypted, nil, map[string]any{
						"jsonrpc": "2.0",
						"id":      rpcReq.ID,
						"error":   map[string]any{"code": -32000, "message": execErr.Error()},
					})
				}
				return
			}
		}
	}
}

func (s *Server) negotiateSessionMode(ctx context.Context, clientPK string, tags nostr.Tags) (mode string, changed bool, err error) {
	mode = "transparent"
	if s.db != nil {
		_ = s.db.QueryRow(ctx, `SELECT payment_interaction FROM public.contextvm_sessions WHERE client_pubkey = $1`, clientPK).Scan(&mode)
	}

	if pi := tags.Find("payment_interaction"); len(pi) >= 2 {
		reqMode := strings.TrimSpace(pi[1])
		if reqMode != "transparent" && reqMode != "explicit_gating" {
			return "", false, fmt.Errorf("%s", reqMode)
		}
		if reqMode != mode {
			changed = true
			mode = reqMode
		} else if reqMode == "explicit_gating" {
			changed = true
		}
		if s.db != nil {
			_, _ = s.db.Exec(ctx, `
				INSERT INTO public.contextvm_sessions (client_pubkey, payment_interaction, updated_at)
				VALUES ($1, $2, NOW())
				ON CONFLICT (client_pubkey) DO UPDATE SET payment_interaction = EXCLUDED.payment_interaction, updated_at = NOW()`,
				clientPK, mode)
		}
	}
	return mode, changed, nil
}

func (s *Server) consumeExplicitGrantIfSettled(ctx context.Context, clientPK, capability string, minAmountSats int64, invHash string) (string, bool) {
	if s.db == nil {
		return "", false
	}
	var paymentHash, status string
	err := s.db.QueryRow(ctx, `
		SELECT payment_hash, status
		FROM public.payment_challenges
		WHERE payer_pubkey = $1
		  AND invocation_hash = $2
		  AND capability = $3
		  AND amount_sats >= $4
		  AND expires_at > NOW()
		  AND status IN ('pending', 'settled')
		ORDER BY created_at DESC LIMIT 1`, clientPK, invHash, capability, minAmountSats).Scan(&paymentHash, &status)
	if err != nil {
		return "", false
	}
	if status == "pending" && s.l402 != nil {
		st, err := s.l402.CheckOrPollSettlement(ctx, paymentHash)
		if err != nil || !st.Settled {
			return "", false
		}
	}
	tag, err := s.db.Exec(ctx, `
		UPDATE public.payment_challenges
		SET status = 'consumed', consumed_at = NOW()
		WHERE payment_hash = $1
		  AND capability = $2
		  AND amount_sats >= $3
		  AND status = 'settled'`, paymentHash, capability, minAmountSats)
	if err != nil || tag.RowsAffected() != 1 {
		return "", false
	}
	return paymentHash, true
}
