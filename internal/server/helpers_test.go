package server

import (
	"bufio"
	"encoding/base64"
	"net/http"
	"strings"
	"testing"
	"time"

	"apistorm/internal/ojson"
)

func basic(name, pass string) string {
	return "Basic " + base64.StdEncoding.EncodeToString([]byte(name+":"+pass))
}

type event struct {
	name string
	data any
}

type events chan event

// listen reads the event stream until the server closes.
func (c *tc) listen() events {
	c.t.Helper()
	res, err := http.Get("http://" + c.s.Addr() + "/api/events")
	if err != nil {
		c.t.Fatal(err)
	}
	out := make(events, 5000)
	go func() {
		defer res.Body.Close()
		sc := bufio.NewScanner(res.Body)
		sc.Buffer(nil, 10<<20)
		name := ""
		for sc.Scan() {
			if n, found := strings.CutPrefix(sc.Text(), "event: "); found {
				name = n
			} else if d, found := strings.CutPrefix(sc.Text(), "data: "); found {
				v, _ := ojson.Parse([]byte(d))
				out <- event{name, v}
			}
		}
	}()
	return out
}

func (e events) wait(t *testing.T, name string) any {
	t.Helper()
	for end := time.After(10 * time.Second); ; {
		select {
		case x := <-e:
			if x.name == name {
				return x.data
			}
		case <-end:
			t.Fatal("no event " + name)
		}
	}
}
