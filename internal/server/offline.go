package server

import (
	"errors"
	"os"
	"strings"

	"apistorm/internal/store"
)

// offline opens the data while no server uses it.
func offline(cfg Config, fn func(*store.Store) error) error {
	if err := os.MkdirAll(cfg.DataDir, 0o700); err != nil {
		return err
	}
	unlock, err := lockDir(cfg.DataDir)
	if err != nil {
		return err
	}
	defer unlock()
	st, err := store.Open(cfg.DataDir, cfg.Secret)
	if err != nil {
		return err
	}
	defer st.Close()
	return fn(st)
}

func MigrateInto(cfg Config, from string) (msg string, err error) {
	err = offline(cfg, func(st *store.Store) error {
		if _, err := st.Get("meta", "started"); err == nil {
			return errors.New(cfg.DataDir + " is already in use. Choose another folder with --data-dir or --instance, or use Import in the page")
		}
		owner := local
		if users, err := st.Users(); err != nil {
			return err
		} else if len(users) > 0 {
			owner = users[0]
		}
		if msg, err = Migrate(st, from, owner); err != nil {
			return err
		}
		_, err = st.Put(store.Put{Kind: "meta", ID: "started", Body: []byte("{}"), Quiet: true})
		return err
	})
	return msg, err
}

func SetPassword(cfg Config, name, password string) error {
	return offline(cfg, func(st *store.Store) error {
		users, err := st.Users()
		if err != nil {
			return err
		}
		for _, u := range users {
			if strings.EqualFold(u.Name, name) {
				_, err := st.UpdateUser(u.ID, u.Role, false, password)
				return err
			}
		}
		return errors.New("there is no user " + name)
	})
}
