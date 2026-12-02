package app

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"

	"github.com/brennanMKE/mailbroker/internal/imapsrc"
	"github.com/brennanMKE/mailbroker/internal/mailsrc"
	"github.com/brennanMKE/mailbroker/internal/secrets"
	"github.com/brennanMKE/mailbroker/internal/store"
)

// imapSource builds the mail source for an IMAP account (issue 0033): the
// connection settings from the account, the app password from the
// Keychain, and the stored messages for threading. A missing password
// wraps mailsrc.ErrReauth, so sync marks the account "reconnect". tlsConfig
// is Config.IMAPTLSConfig (nil means the system roots).
func imapSource(ctx context.Context, st *store.Store, sec secrets.Store, acct store.Account, tlsConfig *tls.Config) (mailsrc.Source, error) {
	pw, err := secrets.LoadIMAPPassword(sec, acct.Email)
	if errors.Is(err, secrets.ErrNotFound) {
		return nil, fmt.Errorf("%w: no IMAP app password is stored for %s", mailsrc.ErrReauth, acct.Email)
	}
	if err != nil {
		return nil, err
	}
	security := imapsrc.TLS
	if acct.IMAP.TLS == store.IMAPTLSStartTLS {
		security = imapsrc.STARTTLS
	}
	aliases, err := st.AccountAliases(ctx, acct.ID)
	if err != nil {
		return nil, err
	}
	return imapsrc.NewSource(imapsrc.SourceConfig{
		IMAP: imapsrc.Config{
			Host:      acct.IMAP.Host,
			Port:      acct.IMAP.Port,
			Security:  security,
			Username:  acct.IMAP.Username,
			Password:  pw,
			TLSConfig: tlsConfig,
		},
		Address: acct.Email,
		Aliases: aliases,
		Known:   knownMessages(st, acct.ID),
	}), nil
}

// locations converts stored IMAP locations for imapsrc.
func locations(in []store.MessageLocation) []mailsrc.Location {
	out := make([]mailsrc.Location, 0, len(in))
	for _, l := range in {
		out = append(out, mailsrc.Location{Mailbox: l.Mailbox, UIDValidity: l.UIDValidity, UID: l.UID})
	}
	return out
}

// knownMessages returns the imapsrc.SourceConfig.Known function for an
// account: its stored messages with their thread IDs, threading headers,
// flags and IMAP locations.
func knownMessages(st *store.Store, accountID int64) func(context.Context) ([]imapsrc.KnownMessage, error) {
	return func(ctx context.Context) ([]imapsrc.KnownMessage, error) {
		rows, err := st.ThreadingMessages(ctx, accountID)
		if err != nil {
			return nil, err
		}
		out := make([]imapsrc.KnownMessage, 0, len(rows))
		for _, r := range rows {
			out = append(out, imapsrc.KnownMessage{
				ID: r.SourceID, ThreadID: r.ThreadSourceID,
				MessageID: r.MessageID, InReplyTo: r.InReplyTo, References: r.References,
				Subject: r.Subject, From: r.From, To: r.To, Cc: r.Cc, Date: r.InternalDate,
				FromMe: r.FromMe, Draft: r.Draft, Labels: r.Labels, Locations: locations(r.Locations),
			})
		}
		return out, nil
	}
}
