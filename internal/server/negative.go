package server

import (
	"errors"
	"slices"

	"apistorm/internal/model"
	"apistorm/internal/negative"
	"apistorm/internal/store"
)

// negativeTests makes wrong variants of requests. Nothing is stored or sent: the page runs the
// returned collection as a test, or saves it.
func (s *Server) negativeTests(c *call) (any, error) {
	var b struct {
		target
		RequestIDs []string `json:"requestIds"` // instead of request; empty takes the whole collection
	}
	if err := c.read(&b); err != nil {
		return nil, err
	}
	t := &b.target
	if err := s.surroundings(t); err != nil {
		return nil, err
	}
	var from []*model.Request
	switch {
	case t.Request != nil:
		from = append(from, t.Request)
	case t.col == nil:
		return nil, model.Errf(400, "Choose a request or a collection")
	default:
		for _, r := range t.col.Requests {
			if len(b.RequestIDs) == 0 || slices.Contains(b.RequestIDs, r.ID) {
				from = append(from, r)
			}
		}
	}
	k, err := s.contractOf(t.CollectionID)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return nil, err
	}
	col := &model.Collection{Name: "Negative tests", Requests: []*model.Request{}}
	if t.col != nil {
		// the scripts after a reply belong to correct requests
		col = &model.Collection{Name: t.col.Name + " - negative tests", Variables: t.col.Variables, Auth: t.col.Auth, Scripts: model.Scripts{Pre: t.col.Scripts.Pre}, Requests: []*model.Request{}}
	}
	cases, described, short := []negative.Case{}, 0, false
	for _, r := range from {
		if !r.IsHTTP() {
			continue
		}
		l, known, cut := negative.Generate(r, t.col, k)
		if short = short || cut; known {
			described++
		}
		for _, x := range l {
			col.Requests = append(col.Requests, x.Request)
		}
		cases = append(cases, l...)
	}
	if len(cases) == 0 {
		return nil, model.Errf(400, "There is no HTTP request to test")
	}
	return ok{"collection": col, "cases": cases, "kinds": negative.Kinds, "requests": len(from), "described": described, "hasDescription": k != nil, "cut": short}, nil
}
