package imapserver

import (
	"fmt"
	"strings"

	"github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/internal/imapwire"
)

func (c *Conn) handleStatus(dec *imapwire.Decoder) error {
	var mailbox string
	if !dec.ExpectSP() || !dec.ExpectMailbox(&mailbox) || !dec.ExpectSP() {
		return dec.Err()
	}

	var options imap.StatusOptions
	err := dec.ExpectList(func() error {
		err := readStatusItem(dec, &options)
		if err != nil {
			return err
		}
		return nil
	})
	if err != nil {
		return err
	}

	if !dec.ExpectCRLF() {
		return dec.Err()
	}

	if options.NumRecent && !c.server.options.caps().Has(imap.CapIMAP4rev1) {
		return &imap.Error{
			Type: imap.StatusResponseTypeBad,
			Text: "Unknown STATUS data item",
		}
	}

	if err := c.checkState(imap.ConnStateAuthenticated); err != nil {
		return err
	}
	if err := c.checkStatusOptions(&options); err != nil {
		return err
	}

	condStoreEnabling := false
	if options.HighestModSeq {
		condStoreEnabling = c.enable(imap.CapCondStore)
		// If the mailbox is the one selected, sendHighestModSeqIfSelected will report HIGHESTMODSEQ
		// second time - as an untagged OK. We MUST (per RFC) send the value twice
		// but we can avoid the duplicate backend work by reusing the same value
		// returned by session.Session, hence mailbox name check.
		// XXX: This will break if mailbox RENAME will keep it selected under new name. Both IMAP4rev1
		// and IMAP4rev2 RFC leave this undefined. Dovecot drops the connection in this case.
		if condStoreEnabling && c.mailbox != mailbox {
			if err := c.sendHighestModSeqIfSelected(); err != nil {
				return err
			}
		}
	}

	data, err := c.session.Status(mailbox, &options)
	if err != nil {
		return err
	}

	if condStoreEnabling && c.mailbox == mailbox {
		if data.HighestModSeq == 0 {
			err = c.writeNoModSeq()
		} else {
			err = c.writeHighestModSeq(data.HighestModSeq)
		}
		if err != nil {
			return err
		}
	}

	return c.writeStatus(data, &options)
}

// checkStatusOptions refuses STATUS data items that depend on a capability
// the connection does not advertise. DELETED-STORAGE requires
// QUOTA=RES-STORAGE (RFC 9208 section 5.1).
func (c *Conn) checkStatusOptions(options *imap.StatusOptions) error {
	if options.DeletedStorage && !c.hasQuotaType(imap.QuotaResourceStorage) {
		return &imap.Error{
			Type: imap.StatusResponseTypeBad,
			Text: "Unknown STATUS data item",
		}
	}
	return nil
}

// checkStatusData returns an error if the session left out a requested
// STATUS data item, so that writeStatus does not dereference a nil pointer.
func checkStatusData(data *imap.StatusData, options *imap.StatusOptions) error {
	var missing string
	switch {
	case options.NumMessages && data.NumMessages == nil:
		missing = "MESSAGES"
	case options.NumUnseen && data.NumUnseen == nil:
		missing = "UNSEEN"
	case options.NumDeleted && data.NumDeleted == nil:
		missing = "DELETED"
	case options.Size && data.Size == nil:
		missing = "SIZE"
	case options.DeletedStorage && data.DeletedStorage == nil:
		missing = "DELETED-STORAGE"
	case options.NumRecent && data.NumRecent == nil:
		missing = "RECENT"
	default:
		return nil
	}
	return fmt.Errorf("imapserver: session did not return STATUS data item %v", missing)
}

func (c *Conn) writeStatus(data *imap.StatusData, options *imap.StatusOptions) error {
	if err := checkStatusData(data, options); err != nil {
		return err
	}

	enc := newResponseEncoder(c)
	defer enc.end()

	enc.Atom("*").SP().Atom("STATUS").SP().Mailbox(data.Mailbox).SP()
	listEnc := enc.BeginList()
	if options.NumMessages {
		listEnc.Item().Atom("MESSAGES").SP().Number(*data.NumMessages)
	}
	if options.UIDNext {
		listEnc.Item().Atom("UIDNEXT").SP().UID(data.UIDNext)
	}
	if options.UIDValidity {
		listEnc.Item().Atom("UIDVALIDITY").SP().Number(data.UIDValidity)
	}
	if options.NumUnseen {
		listEnc.Item().Atom("UNSEEN").SP().Number(*data.NumUnseen)
	}
	if options.NumDeleted {
		listEnc.Item().Atom("DELETED").SP().Number(*data.NumDeleted)
	}
	if options.Size {
		listEnc.Item().Atom("SIZE").SP().Number64(*data.Size)
	}
	if options.AppendLimit {
		listEnc.Item().Atom("APPENDLIMIT").SP()
		if data.AppendLimit != nil {
			enc.Number(*data.AppendLimit)
		} else {
			enc.NIL()
		}
	}
	if options.DeletedStorage {
		listEnc.Item().Atom("DELETED-STORAGE").SP().Number64(*data.DeletedStorage)
	}
	if options.NumRecent {
		listEnc.Item().Atom("RECENT").SP().Number(*data.NumRecent)
	}
	if options.HighestModSeq {
		listEnc.Item().Atom("HIGHESTMODSEQ").SP().ModSeq(data.HighestModSeq)
	}
	listEnc.End()

	return enc.CRLF()
}

func (c *Conn) sendHighestModSeqIfSelected() error {
	// works for SELECT (CONDSTORE) since it does ENABLE CONDSTORE before
	// updating the state to Selected so no duplicate is created
	if err := c.checkState(imap.ConnStateSelected); err != nil {
		return nil
	}

	// Doing STATUS on a currently selected mailbox may be suboptimal
	// and leads to inconsistency risks (depending on how backend handles it)
	// but this avoids needing a separate method to request HighestModSeq
	// for current mailbox.
	status, err := c.session.Status(c.mailbox, &imap.StatusOptions{
		HighestModSeq: true,
	})
	if err != nil {
		return err
	}

	// HIGHESTMODSEQ 0 in STATUS response is same as NOMODSEQ in SELECT response
	// so convert them.
	// https://www.rfc-editor.org/info/rfc7162/#section-3.1.7

	if status.HighestModSeq == 0 {
		return c.writeNoModSeq()
	}
	return c.writeHighestModSeq(status.HighestModSeq)
}

func readStatusItem(dec *imapwire.Decoder, options *imap.StatusOptions) error {
	var name string
	if !dec.ExpectAtom(&name) {
		return dec.Err()
	}
	switch strings.ToUpper(name) {
	case "MESSAGES":
		options.NumMessages = true
	case "UIDNEXT":
		options.UIDNext = true
	case "UIDVALIDITY":
		options.UIDValidity = true
	case "UNSEEN":
		options.NumUnseen = true
	case "DELETED":
		options.NumDeleted = true
	case "SIZE":
		options.Size = true
	case "APPENDLIMIT":
		options.AppendLimit = true
	case "DELETED-STORAGE":
		options.DeletedStorage = true
	case "RECENT":
		options.NumRecent = true
	case "HIGHESTMODSEQ":
		options.HighestModSeq = true
	default:
		return &imap.Error{
			Type: imap.StatusResponseTypeBad,
			Text: "Unknown STATUS data item",
		}
	}
	return nil
}
