package imapsrc

import (
	"context"
	"slices"

	"github.com/emersion/go-imap/v2"
)

// flagsBatch caps the UIDs in one flags-only UID FETCH.
const flagsBatch = 500

// flagsOf runs UID FETCH <uids> (UID FLAGS) on the examined mailbox, adding
// the CONDSTORE modifier (CHANGEDSINCE n) when changedSince is not 0
// (RFC 7162). It returns the flags of each UID the server reported:
// without changedSince every UID that still exists, so one missing from the
// result was expunged; with it only those whose flags changed since that
// mod-sequence. It asks for flags only, never content, so it can't set
// \Seen. It is unexported, like uidsFrom: only Source uses it, to follow
// flag changes and expunges of stored mail (issue 0042).
func (c *Client) flagsOf(ctx context.Context, uids []uint32, changedSince uint64) (map[uint32][]string, error) {
	sorted := slices.Clone(uids)
	slices.Sort(sorted)
	sorted = slices.Compact(sorted)
	out := make(map[uint32][]string, len(sorted))
	for i := 0; i < len(sorted); i += flagsBatch {
		batch := sorted[i:min(i+flagsBatch, len(sorted))]
		set := imap.UIDSet{}
		for _, u := range batch {
			set.AddNum(imap.UID(u))
		}
		err := c.do(ctx, func() error {
			if c.selected == "" {
				return errNotExamined
			}
			opts := &imap.FetchOptions{UID: true, Flags: true, ChangedSince: changedSince}
			bufs, err := c.ic.Fetch(set, opts).Collect()
			if err != nil {
				return err
			}
			for _, b := range bufs {
				u := uint32(b.UID)
				if _, ok := slices.BinarySearch(batch, u); !ok {
					continue // an unsolicited update for another message
				}
				flags := make([]string, 0, len(b.Flags))
				for _, f := range b.Flags {
					flags = append(flags, string(f))
				}
				out[u] = flags
			}
			return nil
		})
		if err != nil {
			return nil, err
		}
	}
	return out, nil
}
