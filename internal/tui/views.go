package tui

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"slices"
	"sort"
	"strings"

	tea "charm.land/bubbletea/v2"
	"github.com/brettinternet/backlog/internal/model"
	"github.com/brettinternet/backlog/internal/project"
	"github.com/brettinternet/backlog/internal/textutil"
)

type selection struct {
	Ref    model.Ref `json:"ref"`
	Group  string    `json:"group,omitempty"`
	Header bool      `json:"header,omitempty"`
}

// viewState persists only the selection. Config is this session's edit of
// Base, the declared view; every launch starts from the declaration.
type viewState struct {
	ID        string             `json:"id"`
	Selection selection          `json:"selection"`
	Config    project.ViewConfig `json:"-"`
	Base      project.ViewConfig `json:"-"`
	folded    *foldState
	foldAll   bool
}

// Session is disposable per-project state, not a source of backlog truth.
type Session struct {
	Version    int         `json:"version"`
	Active     string      `json:"active"`
	Views      []viewState `json:"views"`
	DetailTab  int         `json:"detailTab"`
	DetailOpen bool        `json:"detailOpen"`
	SplitWidth int         `json:"splitWidth"`
}

func LoadSession(cfg project.Config) (*Session, string) {
	data, err := project.ReadUIState(cfg)
	if errors.Is(err, os.ErrNotExist) {
		return nil, ""
	}
	var s Session
	if err == nil {
		err = json.Unmarshal(data, &s)
	}
	if err == nil {
		if s.Version != 1 || len(s.Views) > 1000 || s.DetailTab < 0 || s.DetailTab >= len(detailTabNames) || s.SplitWidth < 0 || s.SplitWidth > 10000 {
			err = fmt.Errorf("invalid UI state")
		}
		seen := map[string]bool{}
		for _, v := range s.Views {
			if v.ID == "" || seen[v.ID] {
				err = fmt.Errorf("invalid view identity")
			}
			seen[v.ID] = true
		}
	}
	if err != nil {
		return nil, "UI state ignored: " + textutil.Line(err.Error())
	}
	return &s, ""
}

// SaveSession is called after Program.Run, outside Bubble Tea callbacks.
func (m Model) SaveSession(cfg project.Config) error {
	m.captureView()
	data, err := json.Marshal(Session{Version: 1, Active: m.views[m.view].ID, Views: m.views, DetailTab: int(m.itemTab()), DetailOpen: m.detailOpen, SplitWidth: m.splitWidth})
	if err != nil {
		return err
	}
	return project.WriteUIState(cfg, data)
}

// HasView reports whether name is a tab: built in or saved.
func HasView(saved []project.SavedView, name string) bool {
	return slices.Contains(viewNames, name) || slices.ContainsFunc(saved, func(v project.SavedView) bool { return v.Name == name })
}
func viewQuery(v project.ViewConfig) string {
	text := v.Query
	if v.Sort != "" {
		text = setQueryField(text, "sort", v.Sort)
	}
	if v.Group != "" {
		text = setQueryField(text, "group", v.Group)
	}
	return text
}
func (m *Model) initViews() {
	for i, name := range viewNames {
		c := project.ViewConfig{Name: name, Query: viewQueries[i], Layout: "list"}
		if name == "Board" {
			c.Layout = "board"
		}
		m.views = append(m.views, viewState{ID: "builtin:" + name, Config: c, Base: c})
	}
	for _, v := range m.opts.Views {
		v.Query = viewQuery(v.ViewConfig)
		v.Sort = ""
		v.Group = ""
		m.views = append(m.views, viewState{ID: v.ID, Config: v.ViewConfig, Base: v.ViewConfig})
	}
	if m.opts.Filter != "" {
		for i := range m.views {
			v := &m.views[i]
			v.Base.Query = strings.TrimSpace(v.Base.Query + " " + m.opts.Filter)
			v.Config = v.Base
		}
	}
	if s := m.opts.Session; s != nil {
		for i := range m.views {
			for _, saved := range s.Views {
				if saved.ID == m.views[i].ID {
					m.views[i].Selection = saved.Selection
					break
				}
			}
			if m.views[i].ID == s.Active {
				m.view = i
			}
		}
		m.detailTab = detailTab(s.DetailTab)
		m.detailOpen = s.DetailOpen
		m.splitWidth = s.SplitWidth
	}
	if m.opts.View != "" {
		for i := range m.views {
			if m.views[i].Base.Name == m.opts.View {
				m.view = i
				break
			}
		}
	}
	m.query = m.views[m.view].Config.Query
	m.restore = &m.views[m.view].Selection
}
func (m *Model) captureView() {
	v := &m.views[m.view]
	v.Config.Query = m.query
	v.folded = m.folded
	v.foldAll = m.foldAll
	if m.restore != nil {
		v.Selection = *m.restore
		return
	}
	if m.selected >= 0 && m.selected < len(m.data.rows) {
		r := m.data.rows[m.selected]
		v.Selection = selection{Ref: r.row.Ref, Group: r.value, Header: r.header != ""}
	}
}
func (m Model) listWidth() int {
	if m.splitWidth == 0 {
		return (m.width - 3) / 2
	}
	return max(30, min(m.splitWidth, m.width-31))
}

type savePrompt struct {
	open, project, busy bool
	name                lineInput
}
type viewSaved struct {
	view  project.SavedView
	state viewState
	err   error
}

func (m Model) updateSave(key tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	if m.save.busy {
		return m, nil
	}
	switch key.String() {
	case "esc":
		m.save = savePrompt{}
	case "tab":
		m.save.project = !m.save.project
	case "enter":
		name := strings.TrimSpace(m.save.name.text)
		if name == "" {
			m.notice = "view name must not be empty"
			return m, nil
		}
		if m.opts.SaveView == nil {
			m.notice = "saving views is unavailable"
			return m, nil
		}
		m.captureView()
		state := m.views[m.view]
		state.Config.Name = name
		state.Config.Sort = ""
		state.Config.Group = ""
		if state.Config.Layout == "stats" {
			state.Config.Since = m.statsSince()
		} else {
			state.Config.Since = ""
		}
		destination, save := m.save.project, m.opts.SaveView
		m.save.busy = true
		return m, func() tea.Msg {
			v, err := save(state.Config, destination)
			return viewSaved{view: v, state: state, err: err}
		}
	default:
		name := m.save.name
		if name.edit(key.String(), key.Text); len(name.text) <= 200 {
			m.save.name = name
		}
	}
	return m, nil
}
func (m *Model) saved(msg viewSaved) {
	m.save = savePrompt{}
	if msg.err != nil {
		m.notice = "save failed: " + textutil.Line(msg.err.Error())
		return
	}
	m.captureView()
	previous := m.views[m.view].ID
	state := msg.state
	state.ID = msg.view.ID
	state.Base = state.Config
	index := -1
	for i, v := range m.views {
		if v.ID == state.ID {
			index = i
			break
		}
	}
	if index < 0 {
		index = len(m.views)
		m.views = append(m.views, state)
	} else {
		m.views[index] = state
	}
	rank := func(id string) int {
		switch {
		case strings.HasPrefix(id, "builtin:"):
			return 0
		case strings.HasPrefix(id, "project:"):
			return 1
		case strings.HasPrefix(id, "user:"):
			return 2
		default:
			return 3
		}
	}
	sort.SliceStable(m.views, func(i, j int) bool { return rank(m.views[i].ID) < rank(m.views[j].ID) })
	for i, v := range m.views {
		if v.ID == previous {
			m.view = i
		}
		if v.ID == state.ID {
			index = i
		}
	}
	m.switchView(index)
	m.notice = "Saved " + textutil.Line(msg.view.Name)
}
