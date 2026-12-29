package server

import (
	"fmt"
	"maps"
	"net/url"
	"slices"
	"strings"

	"apistorm/internal/model"
	"apistorm/internal/suite"
)

// adhoc are things that are not saved in the workspace. The command line sends them with a request.
type adhoc struct {
	Collection *model.Collection `json:"collection"` // instead of collectionId
	Variables  map[string]string `json:"variables"`  // win over the environment and the targets
	Hosts      []*suite.Target   `json:"hosts"`      // more targets
}

func setVars(l []model.KV, vars map[string]string) []model.KV {
	l = slices.DeleteFunc(slices.Clone(l), func(k model.KV) bool { _, found := vars[k.Key]; return found })
	for _, k := range slices.Sorted(maps.Keys(vars)) {
		l = append(l, model.Pair(k, vars[k]))
	}
	return l
}

// environment adds the variables to a copy, so that they are never stored.
func (a *adhoc) environment(e *model.Environment) *model.Environment {
	if len(a.Variables) == 0 {
		return e
	}
	x := model.Environment{}
	if e != nil {
		x = *e
	}
	x.Variables = setVars(x.Variables, a.Variables)
	return &x
}

func hostOf(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	return strings.ToLower(u.Host)
}

// allTargets are the saved targets and the unsaved hosts. A host that is saved as production needs the same confirmation.
func (s *Server) allTargets(ids []string, a *adhoc, def *model.Environment) ([]*suite.Target, error) {
	l, err := s.targets(ids, def)
	if err != nil {
		return nil, err
	}
	for _, t := range l {
		t.Variables = setVars(t.Variables, a.Variables)
	}
	if len(a.Hosts) == 0 {
		return l, nil
	}
	docs, err := s.st.List("target", "")
	if err != nil {
		return nil, err
	}
	all := make([]string, len(docs))
	for i, d := range docs {
		all[i] = d.ID
	}
	saved, err := s.targets(all, nil)
	if err != nil {
		return nil, err
	}
	for i, h := range a.Hosts {
		if h == nil || hostOf(h.URL) == "" {
			return nil, model.Errf(400, "A host needs an address such as https://qa.example.com")
		}
		if h.Name == "" {
			h.Name = hostOf(h.URL)
		}
		h.ID, h.Env, h.Variables = fmt.Sprintf("host-%d", i+1), def, setVars(h.Variables, a.Variables)
		for _, x := range saved {
			h.Production = h.Production || x.Production && hostOf(x.URL) == hostOf(h.URL)
		}
		l = append(l, h)
	}
	return l, nil
}
