package main

import "github.com/emersion/go-imap"

func maxUID(messages []*MboxMessage) uint32 {
	var maximum uint32
	for _, msg := range messages {
		if msg.UID > maximum {
			maximum = msg.UID
		}
	}
	return maximum
}

func resolveSet(set *imap.SeqSet, maximum uint32) *imap.SeqSet {
	if set == nil {
		return nil
	}
	resolved := &imap.SeqSet{}
	for _, sequence := range set.Set {
		start, stop := sequence.Start, sequence.Stop
		if start == 0 {
			start = maximum
		}
		if stop == 0 {
			stop = maximum
		}
		if start != 0 && stop != 0 {
			resolved.AddRange(start, stop)
		}
	}
	return resolved
}

func containsSequence(set *imap.SeqSet, value, maximum uint32) bool {
	return resolveSet(set, maximum).Contains(value)
}

func resolveCriteria(criteria *imap.SearchCriteria, sequenceMax, uidMax uint32) *imap.SearchCriteria {
	resolved := *criteria
	resolved.SeqNum = resolveSet(criteria.SeqNum, sequenceMax)
	resolved.Uid = resolveSet(criteria.Uid, uidMax)
	resolved.Not = nil
	for _, child := range criteria.Not {
		resolved.Not = append(resolved.Not, resolveCriteria(child, sequenceMax, uidMax))
	}
	resolved.Or = nil
	for _, pair := range criteria.Or {
		resolved.Or = append(resolved.Or, [2]*imap.SearchCriteria{
			resolveCriteria(pair[0], sequenceMax, uidMax), resolveCriteria(pair[1], sequenceMax, uidMax),
		})
	}
	return &resolved
}
