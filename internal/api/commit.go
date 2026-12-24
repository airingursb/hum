package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"unicode/utf8"

	"github.com/airingursb/hum/internal/core"
)

// MaxTicketLen is CommitRequest.ticket's maxLength.
const MaxTicketLen = 200

type commitReq struct {
	Ref        string      `json:"ref"`
	Base       string      `json:"base"`
	Message    *string     `json:"message"`
	Ticket     string      `json:"ticket"`
	OnConflict string      `json:"on_conflict"`
	Changes    []changeReq `json:"changes"`
}

// wireCommit is CommitResponse: MergeResponse plus the temporary draft.
type wireCommit struct {
	wireMerge
	DraftID string `json:"draft_id"`
}

// commit is POST /commit (design 7.8, D45): open a temporary draft, write
// and merge it under one Idempotency-Key. The body is decoded strictly
// (CommitRequest has additionalProperties: false), so on_behalf_of, which
// v0.2 does not take, is a 400.
func (rc *reqCtx) commit() (writeOp, error) {
	rc.ec.commit = true // next without a <draft> (commitNext)
	if len(rc.body) == 0 {
		return writeOp{}, badArg("request body is required")
	}
	var req commitReq
	dec := json.NewDecoder(bytes.NewReader(rc.body))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		if f, ok := strings.CutPrefix(err.Error(), "json: unknown field "); ok {
			return writeOp{}, badArg("field " + strings.Trim(f, `"`) + " is not accepted by POST /commit")
		}
		return writeOp{}, unmarshal(rc.body, &req)
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return writeOp{}, badArg("request body is not valid JSON")
	}
	if req.Ref != "" && req.Ref != "main" {
		return writeOp{}, badArg("ref must be main in v0.2")
	}
	if req.Message == nil || *req.Message == "" {
		return writeOp{}, badArg("message is required")
	}
	if utf8.RuneCountInString(*req.Message) > MaxMessageLen {
		return writeOp{}, badArg("message is longer than 10000 characters")
	}
	if utf8.RuneCountInString(req.Ticket) > MaxTicketLen {
		return writeOp{}, badArg("ticket is longer than 200 characters")
	}
	var onConflict core.CommitOnConflict
	switch req.OnConflict {
	case "", "keep_draft":
	case "abandon":
		onConflict = core.CommitAbandon
	default:
		return writeOp{}, badArg("on_conflict must be keep_draft or abandon")
	}
	if len(req.Changes) == 0 {
		return writeOp{}, badArg("changes must hold at least one change")
	}
	if len(req.Changes) > MaxChanges {
		return writeOp{}, tooLarge("at most 1000 changes per commit", MaxChanges, int64(len(req.Changes)))
	}
	changes := make([]core.Change, 0, len(req.Changes))
	for i, c := range req.Changes {
		ch, err := toChange(fmt.Sprintf("changes[%d]", i), c)
		if err != nil {
			return writeOp{}, err
		}
		changes = append(changes, ch)
	}
	in := core.CommitRequest{Ref: req.Ref, Base: req.Base, Message: *req.Message, Ticket: req.Ticket, OnConflict: onConflict, Changes: changes}
	return writeOp{
		run: func(ctx context.Context, idem *core.Idempotency) (any, error) {
			in.Idem = idem
			return rc.s.core.Commit(ctx, rc.caller, in)
		},
		wire: wireAs(func(r core.CommitResult) any {
			return wireCommit{wireMerge: toMerge(r.MergeResult), DraftID: r.DraftID}
		}),
	}, nil
}
