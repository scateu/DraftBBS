package main

import (
	"github.com/emersion/go-imap"
	"github.com/emersion/go-imap/server"
	"github.com/emersion/go-sasl"
)

type loginAuthenticator struct {
	conn     server.Conn
	step     int
	username string
}

func (auth *loginAuthenticator) Next(response []byte) ([]byte, bool, error) {
	switch auth.step {
	case 0:
		if response == nil {
			auth.step = 1
			return []byte("Username:"), false, nil
		}
		auth.username = string(response)
		auth.step = 2
		return []byte("Password:"), false, nil
	case 1:
		auth.username = string(response)
		auth.step = 2
		return []byte("Password:"), false, nil
	case 2:
		auth.step = 3
		user, err := auth.conn.Server().Backend.Login(auth.conn.Info(), auth.username, string(response))
		if err != nil {
			return nil, false, err
		}
		auth.conn.Context().User = user
		auth.conn.Context().State = imap.AuthenticatedState
		return nil, true, nil
	default:
		return nil, false, sasl.ErrUnexpectedClientResponse
	}
}
