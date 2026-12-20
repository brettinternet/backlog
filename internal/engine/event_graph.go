package engine

import (
	"context"
	"database/sql"
	"encoding/json"
	"sort"
	"strings"

	"github.com/brettinternet/backlog/internal/model"
	"github.com/brettinternet/backlog/internal/project"
)

type graphRecord struct {
	Ref                 model.Ref
	Category            model.StatusCategory
	Parent              *model.Ref
	Children, BlockedBy []model.Ref
	Labels, Assignees   []string
	Archived            bool
	HumanStep           bool
}

func refString(r model.Ref) string { return r.Source + ":" + r.ID }

func graphOf(r eventRecord) graphRecord {
	i := r.Item
	return graphRecord{i.Ref, i.Category, i.Parent, i.Children, i.BlockedBy, i.Labels, i.Assignees, r.Archived, model.HasUncheckedHumanStep(*i)}
}

func eventKey(ref model.Ref) string { return refString(canonical(ref)) }

func qualifiedEventRef(ref, owner model.Ref) model.Ref {
	if ref.Source == "" {
		ref.Source = owner.Source
	}
	return ref
}

func writeEventEdges(ctx context.Context, stmt *sql.Stmt, item model.Item) error {
	key := eventKey(item.Ref)
	for _, ref := range append(append([]model.Ref{}, item.BlockedBy...), item.Children...) {
		if _, err := stmt.ExecContext(ctx, key, key, eventKey(qualifiedEventRef(ref, item.Ref))); err != nil {
			return err
		}
	}
	if item.Parent != nil {
		if _, err := stmt.ExecContext(ctx, key, eventKey(qualifiedEventRef(*item.Parent, item.Ref)), key); err != nil {
			return err
		}
	}
	return nil
}

func eventKeyQuery(ctx context.Context, tx *sql.Tx, query string, keys map[string]bool, visit func(*sql.Rows) error) error {
	list := make([]string, 0, len(keys))
	for key := range keys {
		list = append(list, key)
	}
	sort.Strings(list)
	for start := 0; start < len(list); start += 400 {
		batch := list[start:min(start+400, len(list))]
		args := make([]any, len(batch))
		for n, key := range batch {
			args[n] = key
		}
		rows, err := tx.QueryContext(ctx, query+" ("+strings.TrimSuffix(strings.Repeat("?,", len(batch)), ",")+")", args...)
		if err != nil {
			return err
		}
		for rows.Next() {
			if err = visit(rows); err != nil {
				rows.Close()
				return err
			}
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return err
		}
	}
	return nil
}

func affectedEventGraph(ctx context.Context, tx *sql.Tx, changes []eventTransition) (map[string]bool, error) {
	affected := map[string]bool{}
	for _, change := range changes {
		for _, r := range []eventRecord{change.Before, change.After} {
			if r.Item.Ref.ID != "" {
				affected[eventKey(r.Item.Ref)] = true
			}
			if r.Item.Parent != nil {
				affected[eventKey(qualifiedEventRef(*r.Item.Parent, r.Item.Ref))] = true
			}
		}
	}
	frontier := affected
	for len(frontier) > 0 {
		next := map[string]bool{}
		err := eventKeyQuery(ctx, tx, `SELECT owner FROM event_edges WHERE target IN`, frontier, func(rows *sql.Rows) error {
			var key string
			if err := rows.Scan(&key); err != nil {
				return err
			}
			if !affected[key] {
				affected[key] = true
				next[key] = true
			}
			return nil
		})
		if err != nil {
			return nil, err
		}
		frontier = next
	}
	return affected, nil
}

func loadEventGraph(ctx context.Context, tx *sql.Tx, affected map[string]bool) (map[model.Ref]graphRecord, error) {
	keys := map[string]bool{}
	for key := range affected {
		keys[key] = true
	}
	if err := eventKeyQuery(ctx, tx, `SELECT target FROM event_edges WHERE owner IN`, affected, func(rows *sql.Rows) error {
		var key string
		if err := rows.Scan(&key); err != nil {
			return err
		}
		keys[key] = true
		return nil
	}); err != nil {
		return nil, err
	}
	graph := map[model.Ref]graphRecord{}
	err := eventKeyQuery(ctx, tx, `SELECT graph FROM event_records WHERE ref IN`, keys, func(rows *sql.Rows) error {
		var data []byte
		if err := rows.Scan(&data); err != nil {
			return err
		}
		var r graphRecord
		if err := json.Unmarshal(data, &r); err != nil {
			return err
		}
		graph[canonical(r.Ref)] = r
		return nil
	})
	return graph, err
}

func graphReadiness(cfg project.Config, graph map[model.Ref]graphRecord) map[model.Ref]Explanation {
	// Events carry no sprint catalog, so sprint-source items stay ineligible
	// under ready.sprint rather than reporting ready for out-of-sprint work.
	in := Input{Config: cfg.Ready, Me: cfg.Identities(), Archived: map[model.Ref]bool{}, Sources: cfg.Sources}
	for ref, r := range graph {
		item := model.Item{Ref: ref, Category: r.Category, Parent: r.Parent, Children: r.Children, BlockedBy: r.BlockedBy, Labels: r.Labels, Assignees: r.Assignees}
		if r.HumanStep {
			item.Criteria = []model.Criterion{{Text: "Human:"}}
		}
		in.Items = append(in.Items, item)
		in.Archived[ref] = r.Archived
	}
	result, _, _ := assess(in)
	out := map[model.Ref]Explanation{}
	for _, e := range result.Items {
		out[e.Ref] = e
	}
	return out
}
