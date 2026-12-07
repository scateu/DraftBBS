package main

import (
	"github.com/emersion/go-imap"
	"github.com/emersion/go-imap/backend"
)

func (s *MboxStore) publishChanges(board string, previous []*MboxMessage) {
	if s.updates == nil {
		return
	}
	current := s.messages[board]
	present := make(map[uint32]bool, len(current))
	for _, msg := range current {
		present[msg.UID] = true
	}
	changed := len(previous) != len(current)
	for index := len(previous) - 1; index >= 0; index-- {
		if !present[previous[index].UID] {
			changed = true
			s.updates <- &backend.ExpungeUpdate{
				Update: backend.NewUpdate("bbs", board),
				SeqNum: uint32(index + 1),
			}
		}
	}
	if changed {
		status := imap.NewMailboxStatus(board, []imap.StatusItem{imap.StatusMessages})
		status.Messages = uint32(len(current))
		s.updates <- &backend.MailboxUpdate{
			Update:        backend.NewUpdate("bbs", board),
			MailboxStatus: status,
		}
	}
}
