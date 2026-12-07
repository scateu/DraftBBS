package main

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"time"
)

type mailboxState struct {
	Validity uint32
	Next     uint32
	UIDs     map[string]uint32
}

func validBoard(name string) bool {
	return name != "" && name != "." && name != ".." && name != draftsFolder &&
		!strings.HasPrefix(name, ".") && !strings.HasSuffix(name, ".lock") &&
		!strings.ContainsAny(name, "/\\\x00\r\n") && len(name) <= 200
}

func atomicWrite(path string, data []byte) error {
	file, err := os.CreateTemp(filepath.Dir(path), ".draftbbs-write-*")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	if _, err = file.Write(data); err == nil {
		err = file.Sync()
	}
	closeErr := file.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	if err := os.Rename(file.Name(), path); err != nil {
		return err
	}
	dir, err := os.Open(filepath.Dir(path))
	if err != nil {
		return err
	}
	defer dir.Close()
	return dir.Sync()
}

func lockMbox(path string) (func(), error) {
	if info, err := os.Lstat(path); err == nil && !info.Mode().IsRegular() {
		return nil, fmt.Errorf("mbox must be a regular file: %s", path)
	} else if err != nil && !os.IsNotExist(err) {
		return nil, err
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		lock, err := os.OpenFile(path+".lock", os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
		if err == nil {
			lock.Close()
			break
		}
		if !os.IsExist(err) {
			return nil, err
		}
		if time.Now().After(deadline) {
			return nil, fmt.Errorf("mbox is locked: %s", path)
		}
		time.Sleep(25 * time.Millisecond)
	}
	file, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0600)
	if err != nil {
		os.Remove(path + ".lock")
		return nil, err
	}
	for {
		err = syscall.Flock(int(file.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if err == nil {
			break
		}
		if err != syscall.EWOULDBLOCK || time.Now().After(deadline) {
			file.Close()
			os.Remove(path + ".lock")
			return nil, fmt.Errorf("lock mbox: %w", err)
		}
		time.Sleep(25 * time.Millisecond)
	}
	return func() {
		syscall.Flock(int(file.Fd()), syscall.LOCK_UN)
		file.Close()
		os.Remove(path + ".lock")
	}, nil
}

func (s *MboxStore) initialize(boards []string) error {
	s.boards = nil
	seen := map[string]bool{}
	entries, err := os.ReadDir(s.dataDir)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if entry.Type().IsRegular() && validBoard(entry.Name()) {
			boards = append(boards, entry.Name())
		}
	}
	boards = append([]string{"INBOX", fallbackBoard}, boards...)
	for _, board := range boards {
		if !validBoard(board) {
			return fmt.Errorf("invalid board: %q", board)
		}
		if seen[board] {
			continue
		}
		seen[board] = true
		s.boards = append(s.boards, board)
	}
	return nil
}

func (s *MboxStore) statePath(board string) string {
	return filepath.Join(s.dataDir, "."+board+".uids.json")
}

func (s *MboxStore) readState(board string) error {
	state := &mailboxState{}
	data, err := os.ReadFile(s.statePath(board))
	if err == nil {
		if err := json.Unmarshal(data, state); err != nil {
			return fmt.Errorf("invalid UID state: %w", err)
		}
		if state.Validity == 0 || state.Next == 0 || state.UIDs == nil {
			return fmt.Errorf("invalid UID state for %s", board)
		}
	} else if os.IsNotExist(err) {
		var token [4]byte
		if _, err := rand.Read(token[:]); err != nil {
			return err
		}
		state.Validity = binary.BigEndian.Uint32(token[:]) | 1
		state.Next = 1
		state.UIDs = make(map[string]uint32)
	} else {
		return err
	}
	s.states[board] = state
	return nil
}

func (s *MboxStore) assignUIDs(board string) error {
	state := s.states[board]
	active := map[string]uint32{}
	occurrences := map[string]int{}
	for _, msg := range s.messages[board] {
		digest := sha256.Sum256(msg.Raw)
		key := hex.EncodeToString(digest[:])
		occurrences[key]++
		key = fmt.Sprintf("%s:%d", key, occurrences[key])
		uid := state.UIDs[key]
		if uid == 0 {
			if state.Next == ^uint32(0) {
				return fmt.Errorf("UID space exhausted")
			}
			uid = state.Next
			state.Next++
		}
		msg.UID = uid
		active[key] = uid
	}
	state.UIDs = active
	sort.SliceStable(s.messages[board], func(first, second int) bool {
		return s.messages[board][first].UID < s.messages[board][second].UID
	})
	data, err := json.Marshal(state)
	if err != nil {
		return err
	}
	previous, err := os.ReadFile(s.statePath(board))
	if err == nil && bytes.Equal(previous, data) {
		return nil
	}
	return atomicWrite(s.statePath(board), data)
}

func (s *MboxStore) reloadLocked(board string) error {
	data, err := os.ReadFile(s.mboxPath(board))
	if err != nil {
		return err
	}
	s.messages[board] = parseMbox(data)
	if err := s.readState(board); err != nil {
		return err
	}
	return s.assignUIDs(board)
}

func (s *MboxStore) refresh(board string) error {
	if board == draftsFolder {
		return nil
	}
	if !validBoard(board) {
		return fmt.Errorf("invalid board")
	}
	unlock, err := lockMbox(s.mboxPath(board))
	if err != nil {
		return err
	}
	defer unlock()
	previous := append([]*MboxMessage(nil), s.messages[board]...)
	if err := s.reloadLocked(board); err != nil {
		return err
	}
	s.publishChanges(board, previous)
	return nil
}

func (s *MboxStore) change(board string, mutate func() error) error {
	unlock, err := lockMbox(s.mboxPath(board))
	if err != nil {
		return err
	}
	defer unlock()
	beforeReload := append([]*MboxMessage(nil), s.messages[board]...)
	if err := s.reloadLocked(board); err != nil {
		return err
	}
	s.publishChanges(board, beforeReload)
	previous := append([]*MboxMessage(nil), s.messages[board]...)
	if err := mutate(); err != nil {
		return err
	}
	if err := s.saveMbox(board); err != nil {
		return err
	}
	if err := s.reloadLocked(board); err != nil {
		return err
	}
	s.publishChanges(board, previous)
	return nil
}

func (s *MboxStore) uidStatus(board string) (uint32, uint32, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if board == draftsFolder {
		return 1, 1, nil
	}
	if err := s.refresh(board); err != nil {
		return 0, 0, err
	}
	state := s.states[board]
	return state.Validity, state.Next, nil
}

func loadSalt(dataDir string) (string, error) {
	path := filepath.Join(dataDir, ".tripcode-key")
	data, err := os.ReadFile(path)
	if err == nil {
		if len(data) != 64 {
			return "", fmt.Errorf("invalid tripcode key")
		}
		return string(data), nil
	}
	if !os.IsNotExist(err) {
		return "", err
	}
	var token [32]byte
	if _, err := rand.Read(token[:]); err != nil {
		return "", err
	}
	key := hex.EncodeToString(token[:])
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if os.IsExist(err) {
		return loadSalt(dataDir)
	}
	if err != nil {
		return "", err
	}
	if _, err = file.WriteString(key); err == nil {
		err = file.Sync()
	}
	closeErr := file.Close()
	if err != nil {
		return "", err
	}
	if closeErr != nil {
		return "", closeErr
	}
	return key, nil
}
