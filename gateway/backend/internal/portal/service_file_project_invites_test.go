// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package portal

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"op-ai-gateway/internal/store"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestInviteAnswerIdenticalForUnknownEmail(t *testing.T) {
	e := newProjEnv(t)
	p := e.project("usr_o", "Docs")
	known, err := e.svc.InviteToFileProject(e.ctx, "usr_o", p.ID, "usr_w1@example.test", "writer")
	if err != nil {
		t.Fatal(err)
	}
	unknown, err := e.svc.InviteToFileProject(e.ctx, "usr_o", p.ID, "nobody@example.test", "writer")
	if err != nil {
		t.Fatal(err)
	}
	if known.Role != unknown.Role || !known.ExpiresAt.Equal(unknown.ExpiresAt) || !strings.HasPrefix(known.ID, "fpi_") || !strings.HasPrefix(unknown.ID, "fpi_") ||
		reflect.TypeOf(known) != reflect.TypeOf(unknown) || known.Email != "usr_w1@example.test" || unknown.Email != "nobody@example.test" {
		t.Fatalf("answers differ in shape: %+v vs %+v", known, unknown)
	}
	mails := e.drainMails()
	if len(mails) != 1 || mails[0].To != "usr_w1@example.test" || mails[0].ProjectName != "Docs" || mails[0].InviterName != "usr_o" || len(mails[0].Token) != 64 {
		t.Fatalf("mails = %+v, want exactly one, to the known address", mails)
	}
	// Both addresses are listed, the unknown one too.
	list, err := e.svc.ListFileProjectInvites(e.ctx, "usr_o", p.ID)
	if err != nil || len(list) != 2 {
		t.Fatalf("invites = %+v, %v", list, err)
	}
	// Only the token's hash is stored.
	invs, _ := e.projects.FileProjectInvites(e.ctx, p.ID)
	for _, inv := range invs {
		if inv.TokenSHA256 == mails[0].Token || inv.TokenSHA256 != hashInviteToken(mails[0].Token) && inv.EmailNorm == "usr_w1@example.test" {
			t.Fatalf("stored invite = %+v", inv)
		}
	}
}

func TestInviteMailOnlyForActiveUsersAndAddressIsCaseInsensitive(t *testing.T) {
	e := newProjEnv(t)
	p := e.project("usr_o", "Docs")
	e.setUserStatus("usr_r", store.UserStatusDisabled)
	for _, addr := range []string{"usr_r@example.test", " USR_W1@Example.Test ", "not an address", "A <usr_s@example.test>", ""} {
		_, err := e.svc.InviteToFileProject(e.ctx, "usr_o", p.ID, addr, "reader")
		if strings.Contains(addr, "usr_r@") && err != nil || strings.Contains(strings.ToLower(addr), "usr_w1") && err != nil {
			t.Fatalf("%q = %v", addr, err)
		}
		if (addr == "not an address" || addr == "" || strings.HasPrefix(addr, "A <")) && !errors.Is(err, ErrFileProjectEmailInvalid) {
			t.Fatalf("%q = %v, want email invalid", addr, err)
		}
	}
	mails := e.drainMails()
	if len(mails) != 1 || mails[0].To != "usr_w1@example.test" {
		t.Fatalf("mails = %+v, want one, to the active user (disabled user gets none)", mails)
	}
	if _, err := e.svc.InviteToFileProject(e.ctx, "usr_o", p.ID, "x@example.test", "owner"); !errors.Is(err, ErrFileProjectRoleInvalid) {
		t.Fatalf("owner role = %v", err)
	}
}

func TestReinviteReplacesToken(t *testing.T) {
	e := newProjEnv(t)
	p := e.project("usr_o", "Docs")
	first, _ := e.svc.InviteToFileProject(e.ctx, "usr_o", p.ID, "usr_w1@example.test", "reader")
	oldMail := e.drainMails()
	second, err := e.svc.InviteToFileProject(e.ctx, "usr_o", p.ID, "usr_w1@example.test", "writer")
	if err != nil {
		t.Fatal(err)
	}
	if first.ID != second.ID || second.Role != "writer" {
		t.Fatalf("first %+v, second %+v; want one invite, replaced", first, second)
	}
	mails := append(oldMail, e.drainMails()...)
	if len(mails) != 2 || mails[0].Token == mails[1].Token {
		t.Fatalf("mails = %+v, want two with different tokens", mails)
	}
	if _, err := e.svc.AcceptFileProjectInvite(e.ctx, "usr_w1", mails[0].Token); !errors.Is(err, ErrFileProjectInviteNotFound) {
		t.Fatalf("old token = %v, want invite_not_found", err)
	}
	got, err := e.svc.AcceptFileProjectInvite(e.ctx, "usr_w1", mails[1].Token)
	if err != nil || got.Role != "writer" {
		t.Fatalf("new token = %+v, %v", got, err)
	}
}

func TestInviteAcceptNeedsMatchingEmail(t *testing.T) {
	e := newProjEnv(t)
	p := e.project("usr_o", "Docs")
	if _, err := e.svc.InviteToFileProject(e.ctx, "usr_o", p.ID, "USR_W1@example.test", "reader"); err != nil {
		t.Fatal(err)
	}
	token := e.drainMails()[0].Token
	if _, err := e.svc.AcceptFileProjectInvite(e.ctx, "usr_w2", token); !errors.Is(err, ErrFileProjectInviteNotFound) {
		t.Fatalf("other user = %v, want invite_not_found", err)
	}
	if _, err := e.svc.AcceptFileProjectInvite(e.ctx, "usr_w1", "0000"); !errors.Is(err, ErrFileProjectInviteNotFound) {
		t.Fatalf("unknown token = %v", err)
	}
	got, err := e.svc.AcceptFileProjectInvite(e.ctx, "usr_w1", token)
	if err != nil || got.Role != "reader" || got.ID != p.ID || len(got.Members) != 2 {
		t.Fatalf("invited user = %+v, %v", got, err)
	}
	if invs, _ := e.projects.FileProjectInvites(e.ctx, p.ID); len(invs) != 0 {
		t.Fatalf("the invite survived: %+v", invs)
	}
	if _, err := e.svc.AcceptFileProjectInvite(e.ctx, "usr_w1", token); !errors.Is(err, ErrFileProjectInviteNotFound) {
		t.Fatalf("second accept = %v, want invite_not_found", err)
	}
}

func TestAcceptNeverChangesAnExistingRole(t *testing.T) {
	e := newProjEnv(t)
	p := e.project("usr_o", "Docs")
	if _, err := e.svc.InviteToFileProject(e.ctx, "usr_o", p.ID, "usr_o@example.test", "reader"); err != nil {
		t.Fatal(err)
	}
	token := e.drainMails()[0].Token
	got, err := e.svc.AcceptFileProjectInvite(e.ctx, "usr_o", token)
	if err != nil || got.Role != FileProjectRoleOwner {
		t.Fatalf("owner accepting an invite to the own project = %+v, %v; want still owner", got, err)
	}
}

func TestInviteToDeletedProjectCannotBeAccepted(t *testing.T) {
	e := newProjEnv(t)
	p := e.project("usr_o", "Docs")
	if _, err := e.svc.InviteToFileProject(e.ctx, "usr_o", p.ID, "usr_w1@example.test", "reader"); err != nil {
		t.Fatal(err)
	}
	token := e.drainMails()[0].Token
	if err := e.svc.DeleteFileProject(e.ctx, "usr_o", p.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := e.svc.AcceptFileProjectInvite(e.ctx, "usr_w1", token); !errors.Is(err, ErrFileProjectInviteNotFound) {
		t.Fatalf("accept after delete = %v", err)
	}
}

func TestInviteExpiresAfterSevenDays(t *testing.T) {
	e := newProjEnv(t)
	p := e.project("usr_o", "Docs")
	dto, err := e.svc.InviteToFileProject(e.ctx, "usr_o", p.ID, "usr_w1@example.test", "writer")
	if err != nil {
		t.Fatal(err)
	}
	if want := e.now.Add(7 * 24 * time.Hour); !dto.ExpiresAt.Equal(want) {
		t.Fatalf("expires %v, want %v", dto.ExpiresAt, want)
	}
	token := e.drainMails()[0].Token
	e.advance(7*24*time.Hour + time.Second)
	if list, _ := e.svc.ListFileProjectInvites(e.ctx, "usr_o", p.ID); len(list) != 0 {
		t.Fatalf("an expired invite is listed: %+v", list)
	}
	if _, err := e.svc.AcceptFileProjectInvite(e.ctx, "usr_w1", token); !errors.Is(err, ErrFileProjectInviteNotFound) {
		t.Fatalf("expired accept = %v, want invite_not_found", err)
	}
}

func TestInviteStillValidAtSevenDays(t *testing.T) {
	e := newProjEnv(t)
	p := e.project("usr_o", "Docs")
	if _, err := e.svc.InviteToFileProject(e.ctx, "usr_o", p.ID, "usr_w1@example.test", "writer"); err != nil {
		t.Fatal(err)
	}
	token := e.drainMails()[0].Token
	e.advance(7 * 24 * time.Hour)
	if _, err := e.svc.AcceptFileProjectInvite(e.ctx, "usr_w1", token); err != nil {
		t.Fatalf("accept at exactly seven days = %v", err)
	}
}

func TestInviteRateLimited(t *testing.T) {
	e := newProjEnv(t)
	p := e.project("usr_o", "Docs")
	q := e.project("usr_o", "More")
	invite := func(i int) error {
		proj := p.ID
		if i%2 == 1 {
			proj = q.ID // the limit counts across projects
		}
		_, err := e.svc.InviteToFileProject(e.ctx, "usr_o", proj, fmt.Sprintf("n%d@example.test", i), "reader")
		return err
	}
	for i := 0; i < 20; i++ {
		if err := invite(i); err != nil {
			t.Fatalf("invite %d = %v", i+1, err)
		}
	}
	if err := invite(20); !errors.Is(err, ErrFileProjectInviteRateLimited) {
		t.Fatalf("21st invite = %v, want rate limited", err)
	}
	e.advance(time.Hour + time.Second)
	if err := invite(20); err != nil {
		t.Fatalf("invite after the window = %v", err)
	}
	e.drainMails()
}

func TestInviteNeedsSMTP(t *testing.T) {
	e := newProjEnv(t)
	p := e.project("usr_o", "Docs")
	setFilesSetting(t, e.svc, smtpEnabledKey, "false")
	if _, err := e.svc.InviteToFileProject(e.ctx, "usr_o", p.ID, "usr_w1@example.test", "reader"); !errors.Is(err, ErrFileProjectMailUnavailable) {
		t.Fatalf("SMTP off = %v, want mail unavailable", err)
	}
	if invs, _ := e.projects.FileProjectInvites(e.ctx, p.ID); len(invs) != 0 {
		t.Fatalf("a row was stored: %+v", invs)
	}
	setFilesSetting(t, e.svc, smtpEnabledKey, "true")
	e.svc.SetFileProjectInviteSender(nil)
	if _, err := e.svc.InviteToFileProject(e.ctx, "usr_o", p.ID, "usr_w1@example.test", "reader"); !errors.Is(err, ErrFileProjectMailUnavailable) {
		t.Fatalf("no sender = %v, want mail unavailable", err)
	}
}

func TestInviteSendFailureDoesNotChangeTheAnswer(t *testing.T) {
	e := newProjEnv(t)
	p := e.project("usr_o", "Docs")
	quiet := slog.New(slog.NewTextHandler(io.Discard, nil))
	defer slog.SetDefault(slog.Default())
	slog.SetDefault(quiet)
	e.svc.SetFileProjectInviteSender(func(_ context.Context, m FileProjectInviteMail) error { return errors.New("smtp down for " + m.To) })
	if _, err := e.svc.InviteToFileProject(e.ctx, "usr_o", p.ID, "usr_w1@example.test", "reader"); err != nil {
		t.Fatalf("answer after a failing send = %v", err)
	}
	e.svc.WaitFileProjectInviteSends()
	if invs, _ := e.projects.FileProjectInvites(e.ctx, p.ID); len(invs) != 1 {
		t.Fatalf("invites = %+v", invs)
	}
}

func TestRevokeInvite(t *testing.T) {
	e := newProjEnv(t)
	p := e.project("usr_o", "Docs")
	other := e.project("usr_w1", "Other")
	dto, _ := e.svc.InviteToFileProject(e.ctx, "usr_o", p.ID, "usr_s@example.test", "reader")
	token := e.drainMails()[0].Token
	if err := e.svc.RevokeFileProjectInvite(e.ctx, "usr_w1", other.ID, dto.ID); !errors.Is(err, ErrFileProjectInviteNotFound) {
		t.Fatalf("revoking another project's invite = %v", err)
	}
	if err := e.svc.RevokeFileProjectInvite(e.ctx, "usr_o", p.ID, dto.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := e.svc.AcceptFileProjectInvite(e.ctx, "usr_s", token); !errors.Is(err, ErrFileProjectInviteNotFound) {
		t.Fatalf("accept after revoke = %v", err)
	}
	if err := e.svc.RevokeFileProjectInvite(e.ctx, "usr_o", p.ID, dto.ID); !errors.Is(err, ErrFileProjectInviteNotFound) {
		t.Fatalf("revoke twice = %v", err)
	}
}

func TestInviteRateLimitCountsReinvitesOfOneAddress(t *testing.T) {
	e := newProjEnv(t)
	p := e.project("usr_o", "Docs")
	for i := 0; i < 20; i++ {
		if _, err := e.svc.InviteToFileProject(e.ctx, "usr_o", p.ID, "usr_w1@example.test", "reader"); err != nil {
			t.Fatalf("invite %d = %v", i+1, err)
		}
	}
	if _, err := e.svc.InviteToFileProject(e.ctx, "usr_o", p.ID, "usr_w1@example.test", "reader"); !errors.Is(err, ErrFileProjectInviteRateLimited) {
		t.Fatalf("21st re-invite = %v, want rate limited", err)
	}
	if got := e.drainMails(); len(got) != 20 {
		t.Fatalf("%d mails, want 20", len(got))
	}
}

func TestInviteRateLimitCountsInviteRevokeLoop(t *testing.T) {
	e := newProjEnv(t)
	p := e.project("usr_o", "Docs")
	for i := 0; i < 20; i++ {
		dto, err := e.svc.InviteToFileProject(e.ctx, "usr_o", p.ID, "usr_w1@example.test", "reader")
		if err != nil {
			t.Fatalf("invite %d = %v", i+1, err)
		}
		if err := e.svc.RevokeFileProjectInvite(e.ctx, "usr_o", p.ID, dto.ID); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := e.svc.InviteToFileProject(e.ctx, "usr_o", p.ID, "usr_w1@example.test", "reader"); !errors.Is(err, ErrFileProjectInviteRateLimited) {
		t.Fatalf("21st invite after revokes = %v, want rate limited", err)
	}
	if invs, _ := e.projects.FileProjectInvites(e.ctx, p.ID); len(invs) != 0 {
		t.Fatalf("the refused invite stored a row: %+v", invs)
	}
	e.drainMails()
}

func TestInviteRateLimitCountsUnknownAddressesToo(t *testing.T) {
	e := newProjEnv(t)
	p := e.project("usr_o", "Docs")
	for i := 0; i < 20; i++ {
		if _, err := e.svc.InviteToFileProject(e.ctx, "usr_o", p.ID, "nobody@example.test", "reader"); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := e.svc.InviteToFileProject(e.ctx, "usr_o", p.ID, "nobody@example.test", "reader"); !errors.Is(err, ErrFileProjectInviteRateLimited) {
		t.Fatalf("21st = %v", err)
	}
}
