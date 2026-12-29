package handler

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"slices"
	"sort"
	"strings"
	"time"
)

// batchItem is one record's target end-state for writeBatch.
type batchItem struct {
	Create bool
	Type   string
	OrbID  string
	// Version is the version the caller read. An update is refused, and nothing
	// in the batch is written, when the stored version has moved.
	Version int
	// Scalars maps GraphQL field names to values.
	Scalars map[string]any
	// Links maps a link field to target orbIds: one for a single link, the
	// members to ADD for a list.
	Links map[string][]string
	// Clear names fields to unset, scalar or link.
	Clear []string
	// Before is the audit before-state of the fields this write changes.
	Before map[string]any
}

type batchRequest struct {
	Items  []batchItem
	Actor  string
	Caller callerRole
	Gate   gateMode
	Origin auditOrigin
	// OpName is the audit operationName.
	OpName string
	// Namespace, when set, is the namespace the batch writes into. Its Namespace
	// node is created in the same transaction when missing.
	Namespace string
}

type batchResult struct {
	Bypassed string
	Written  int
	// CreatedNamespace is true when the batch created its Namespace node.
	CreatedNamespace bool
}

// batchNode is what the pre-read returns for one existing record.
type batchNode struct {
	UID     string
	Types   []string
	Version int
	// Edges maps a DQL uid predicate to the uids it currently holds.
	Edges map[string][]string
}

// writeBatch writes every item in ONE DQL upsert transaction: all of it, or
// none of it.
//
// DGraph's GraphQL layer cannot do this — each mutation field is its own
// transaction (DGRAPH.md § One mutation is one transaction) — so the batch is
// written in DQL, and what GraphQL would have done is done here: both ends of
// every @hasInverse link, and the stamps. It runs the same approval gate as
// writeToDGraph and writes one audit event per record, so it is a second
// dialect behind the same chokepoint, not a second way round it.
func (h *GraphQL) writeBatch(ctx context.Context, req batchRequest) (batchResult, error) {
	var res batchResult
	if len(req.Items) == 0 {
		return res, nil
	}
	if h.sharedFields == nil {
		return res, fmt.Errorf("batch write: schema metadata is unavailable")
	}
	base := strings.TrimSuffix(h.dgraphURL, "/graphql")

	preds, err := dqlPredicates(ctx, base)
	if err != nil {
		return res, err
	}
	sch := batchSchema{h: h, ctx: ctx, preds: preds}

	creating := map[string]int{}
	for i, it := range req.Items {
		if it.Create {
			creating[it.OrbID] = i
		}
	}

	// Pre-read every existing record the batch touches: the records it updates,
	// and every link target. Their edges are what inverse maintenance needs.
	need := map[string]bool{}
	readPreds := map[string]bool{}
	for _, it := range req.Items {
		if !it.Create {
			need[it.OrbID] = true
		}
		for f, targets := range it.Links {
			fwd := sch.pred(it.Type, f)
			if !it.Create && !sch.isList(fwd) {
				readPreds[fwd] = true
			}
			for _, t := range targets {
				if _, c := creating[t]; !c {
					need[t] = true
				}
			}
			if far := sch.inverse(it.Type, f); far != "" {
				for _, tt := range sch.targetTypes(it.Type, f) {
					readPreds[sch.pred(tt, far)] = true
				}
			}
		}
		for _, f := range it.Clear {
			if sch.isLink(it.Type, f) {
				readPreds[sch.pred(it.Type, f)] = true
			}
		}
	}
	nodes, err := readBatchNodes(ctx, base, keys(need), keys(readPreds))
	if err != nil {
		return res, err
	}

	var missing, dangling, moved, taken []string
	for _, it := range req.Items {
		n, exists := nodes[it.OrbID]
		switch {
		case it.Create && exists:
			taken = append(taken, it.OrbID)
		case !it.Create && !exists:
			missing = append(missing, it.OrbID)
		case !it.Create && n.Version != it.Version:
			moved = append(moved, it.OrbID)
		}
		for _, targets := range it.Links {
			for _, t := range targets {
				if _, c := creating[t]; !c && nodes[t].UID == "" {
					dangling = append(dangling, t)
				}
			}
		}
	}
	if len(missing) > 0 {
		sort.Strings(missing)
		return res, &preflightError{Status: http.StatusConflict, Code: CodeTargetMissing,
			Message: fmt.Sprintf("%s no longer exists, and an update does not create it", strings.Join(dedupe(missing), ", ")),
			Hint:    "Nothing was written. Re-read the records and try again."}
	}
	if len(dangling) > 0 {
		sort.Strings(dangling)
		return res, &preflightError{Status: http.StatusConflict, Code: CodeTargetMissing,
			Message: fmt.Sprintf("a link points at %s, which does not exist", strings.Join(dedupe(dangling), ", ")),
			Hint:    "Nothing was written. Create the record it links to, or remove the link."}
	}
	if len(taken) > 0 || len(moved) > 0 {
		return res, staleBatchError(append(taken, moved...))
	}

	ref := func(orbID string) string {
		if i, c := creating[orbID]; c {
			return fmt.Sprintf("_:c%d", i)
		}
		return nodes[orbID].UID
	}

	now := time.Now().UTC().Format(time.RFC3339)
	var set, del []map[string]any
	for _, it := range req.Items {
		self := ref(it.OrbID)
		node := map[string]any{"uid": self}
		if it.Create {
			ns, _, _ := strings.Cut(it.OrbID, ":")
			node["dgraph.type"] = sch.dgraphTypes(it.Type)
			node["ConfigItem.orbId"] = it.OrbID
			node["ConfigItem.namespace"] = ns
			node["ConfigItem.version"] = 1
			node["ConfigItem.createdBy"] = req.Actor
			node["ConfigItem.createdAt"] = now
		} else {
			node["ConfigItem.version"] = it.Version + 1
		}
		node["ConfigItem.updatedBy"] = req.Actor
		node["ConfigItem.updatedAt"] = now
		for f, v := range it.Scalars {
			node[sch.pred(it.Type, f)] = v
		}
		set = append(set, node)

		for _, f := range it.Clear {
			p := sch.pred(it.Type, f)
			if !sch.isLink(it.Type, f) {
				del = append(del, map[string]any{"uid": self, p: nil})
				continue
			}
			far := sch.inverse(it.Type, f)
			for _, old := range nodes[it.OrbID].Edges[p] {
				del = append(del, map[string]any{"uid": self, p: map[string]any{"uid": old}})
				if far != "" {
					for _, tt := range sch.targetTypes(it.Type, f) {
						del = append(del, map[string]any{"uid": old, sch.pred(tt, far): map[string]any{"uid": self}})
					}
				}
			}
		}

		for f, targets := range it.Links {
			fwd := sch.pred(it.Type, f)
			fwdList := sch.isList(fwd)
			far := sch.inverse(it.Type, f)
			if !fwdList && !it.Create && far != "" {
				// Re-pointing a single link: the old target stops listing us.
				for _, old := range nodes[it.OrbID].Edges[fwd] {
					if len(targets) == 1 && old == ref(targets[0]) {
						continue
					}
					for _, tt := range sch.targetTypes(it.Type, f) {
						del = append(del, map[string]any{"uid": old, sch.pred(tt, far): map[string]any{"uid": self}})
					}
				}
			}
			for _, t := range targets {
				tref := ref(t)
				if fwdList {
					set = append(set, map[string]any{"uid": self, fwd: []map[string]any{{"uid": tref}}})
				} else {
					set = append(set, map[string]any{"uid": self, fwd: map[string]any{"uid": tref}})
				}
				if far == "" {
					continue
				}
				inv := sch.pred(sch.concreteType(nodes[t], creatingType(req.Items, creating, t), it.Type, f), far)
				if sch.isList(inv) {
					set = append(set, map[string]any{"uid": tref, inv: []map[string]any{{"uid": self}}})
					continue
				}
				set = append(set, map[string]any{"uid": tref, inv: map[string]any{"uid": self}})
				// A single inverse already held by someone else: that record
				// loses its link to the target, as GraphQL's @hasInverse does.
				for _, z := range nodes[t].Edges[inv] {
					if z != self {
						del = append(del, map[string]any{"uid": z, fwd: map[string]any{"uid": tref}})
					}
				}
			}
		}
	}

	// One guard over one mutation block: every updated record still at the
	// version read, and no created orbId already taken. DGraph applies @if per
	// block, so a single block is what makes it a single guard.
	byVersion := map[int][]string{}
	var created []string
	for _, it := range req.Items {
		if it.Create {
			created = append(created, it.OrbID)
			continue
		}
		byVersion[it.Version] = append(byVersion[it.Version], nodes[it.OrbID].UID)
	}
	var blocks, conds []string
	want := map[string]int{}
	vs := make([]int, 0, len(byVersion))
	for v := range byVersion {
		vs = append(vs, v)
	}
	sort.Ints(vs)
	for i, v := range vs {
		uids := byVersion[v]
		name := fmt.Sprintf("v%d", i)
		blocks = append(blocks,
			fmt.Sprintf(`%s as var(func: uid(%s)) @filter(eq(ConfigItem.version, %d))`, name, strings.Join(uids, ","), v),
			fmt.Sprintf(`c%s(func: uid(%s)) { count(uid) }`, name, name))
		conds = append(conds, fmt.Sprintf("eq(len(%s), %d)", name, len(uids)))
		want["c"+name] = len(uids)
	}
	if len(created) > 0 {
		ids, _ := json.Marshal(created)
		blocks = append(blocks,
			fmt.Sprintf(`ex as var(func: eq(ConfigItem.orbId, %s))`, ids),
			`cex(func: uid(ex)) { count(uid) }`)
		conds = append(conds, "eq(len(ex), 0)")
		want["cex"] = 0
	}
	if req.Namespace != "" {
		name, _ := json.Marshal(req.Namespace)
		blocks = append(blocks,
			fmt.Sprintf(`nsx as var(func: eq(Namespace.name, %s))`, name),
			`cnsx(func: uid(nsx)) { count(uid) }`)
	}

	if req.Gate == gateEnforce {
		orbIDs := make([]string, 0, len(req.Items))
		types := map[string]bool{}
		for _, it := range req.Items {
			orbIDs = append(orbIDs, it.OrbID)
			types[it.Type] = true
		}
		bypassed, gerr := h.checkPolicyFor(ctx, orbIDs, keys(types), req.Caller, req.Actor)
		if gerr != nil {
			return res, gerr
		}
		res.Bypassed = bypassed
	}

	mutation := map[string]any{"cond": "@if(" + strings.Join(conds, " AND ") + ")", "set": set}
	if len(del) > 0 {
		mutation["delete"] = del
	}
	mutations := []map[string]any{mutation}
	if req.Namespace != "" {
		// The records' guard as well: a refused batch must not leave an empty
		// namespace behind.
		mutations = append(mutations, map[string]any{
			"cond": "@if(" + strings.Join(append(slices.Clone(conds), "eq(len(nsx), 0)"), " AND ") + ")",
			"set": []map[string]any{{"uid": "_:namespace", "dgraph.type": "Namespace", "Namespace.name": req.Namespace,
				"Namespace.createdBy": req.Actor, "Namespace.createdAt": now}},
		})
	}
	body, err := json.Marshal(map[string]any{
		"query":     "{ " + strings.Join(blocks, " ") + " }",
		"mutations": mutations,
	})
	if err != nil {
		return res, fmt.Errorf("encode batch upsert: %w", err)
	}
	raw, err := postDQL(ctx, base+"/mutate?commitNow=true", "application/json", body)
	if err != nil {
		return res, err
	}
	var parsed struct {
		Data struct {
			Queries map[string][]struct {
				Count int `json:"count"`
			} `json:"queries"`
		} `json:"data"`
		Errors []struct {
			Message string `json:"message"`
		} `json:"errors"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return res, fmt.Errorf("decode batch upsert: %w", err)
	}
	if len(parsed.Errors) > 0 {
		return res, fmt.Errorf("batch upsert refused by DGraph; nothing was written: %s", parsed.Errors[0].Message)
	}
	for name, n := range want {
		got := 0
		if rows := parsed.Data.Queries[name]; len(rows) > 0 {
			got = rows[0].Count
		}
		if got != n {
			// The guard went false between the pre-read and the commit. DGraph
			// still answers Success; nothing was written.
			return res, staleBatchError(nil)
		}
	}

	if req.Namespace != "" {
		rows := parsed.Data.Queries["cnsx"]
		res.CreatedNamespace = len(rows) == 0 || rows[0].Count == 0
	}

	res.Written = len(req.Items)
	h.auditBatch(req, res.Bypassed, res.CreatedNamespace)
	return res, nil
}

// auditBatch writes one event per record, in one PostgreSQL transaction. A
// created namespace is recorded in the event of the data center created with
// it, or else the first record, as the UI's create flow records it: there is no
// orbId of its own for the audit log to find it by.
func (h *GraphQL) auditBatch(req batchRequest, bypassed string, createdNamespace bool) {
	if h.db == nil {
		return
	}
	nsAt := -1
	if createdNamespace {
		nsAt = namespaceEventAt(req.Items)
	}
	events := make([]auditEventSpec, 0, len(req.Items))
	for i, it := range req.Items {
		set := map[string]any{}
		for k, v := range it.Scalars {
			set[k] = v
		}
		for k, targets := range it.Links {
			set[k] = linkValue(targets)
		}
		// Each event records the GraphQL mutation that writes this one record,
		// in the shape a write through /graphql records, so audit consumers and
		// the `changes` diff read every write alike.
		var op, decl, call string
		var vars map[string]any
		if it.Create {
			op = "add" + it.Type
			set["orbId"] = it.OrbID
			decl = fmt.Sprintf("$input: [Add%sInput!]!", it.Type)
			call = fmt.Sprintf("add%s(input: $input) { numUids }", it.Type)
			vars = map[string]any{"input": []any{set}}
		} else {
			op = "update" + it.Type
			remove := map[string]any{}
			for _, f := range it.Clear {
				if v := it.Before[f]; v != nil {
					remove[f] = v
				}
			}
			decl = fmt.Sprintf("$orbId: String!, $set: %sPatch!, $remove: %sPatch", it.Type, it.Type)
			call = fmt.Sprintf("update%s(input: {filter: {orbId: {eq: $orbId}}, set: $set, remove: $remove}) { numUids }", it.Type)
			vars = map[string]any{"orbId": it.OrbID, "set": set}
			if len(remove) > 0 {
				vars["remove"] = remove
			}
		}
		ops, types := []string{op}, []string{it.Type}
		if i == nsAt {
			decl = "$ns: [AddNamespaceInput!]!, " + decl
			call = "addNamespace(input: $ns, upsert: true) { numUids } " + call
			vars["ns"] = []any{map[string]any{"name": req.Namespace}}
			ops, types = []string{"addNamespace", op}, []string{"Namespace", it.Type}
		}
		query := fmt.Sprintf("mutation %s(%s) { %s }", req.OpName, decl, call)
		details := map[string]any{"operationName": req.OpName, "query": query, "variables": vars}
		if !it.Create && it.Before != nil {
			details["before"] = it.Before
		}
		if bypassed != "" {
			details["privileged"] = true
			details["bypassedPolicy"] = bypassed
		}
		events = append(events, auditEventSpec{
			Category: "data", Actor: req.Actor, OpName: req.OpName,
			Operations: ops, ResourceTypes: types, ResourceIDs: []string{it.OrbID},
			Details: details, Origin: req.Origin,
		})
	}
	writeAuditEvents(h.db, h.logger, events)
}

// namespaceEventAt picks the record whose audit event records the namespace's
// creation: the data center created with it, else the first created record.
func namespaceEventAt(items []batchItem) int {
	first := -1
	for i, it := range items {
		if !it.Create {
			continue
		}
		if it.Type == "DataCenter" {
			return i
		}
		if first < 0 {
			first = i
		}
	}
	return max(first, 0)
}

func staleBatchError(orbIDs []string) error {
	msg := "Records changed after they were read, so nothing was written."
	if len(orbIDs) > 0 {
		sort.Strings(orbIDs)
		msg = "These records changed after they were read, so nothing was written: " + strings.Join(dedupe(orbIDs), ", ")
	}
	return &preflightError{Status: http.StatusConflict, Code: CodeMVCCConflict, Message: msg,
		Hint: "Read them again and retry."}
}

// batchSchema answers the schema questions a DQL write needs.
type batchSchema struct {
	h     *GraphQL
	ctx   context.Context
	preds map[string]bool // DQL predicate -> is a list
}

func (s batchSchema) meta(t string) []string { return s.h.sharedFields.Meta(t).Implements }

// pred is the DQL predicate for a field: named after the type that DECLARES it,
// which for an interface field is the interface (DGRAPH.md § Schema rules).
func (s batchSchema) pred(typeName, field string) string {
	if interfaceFields[field] {
		return "ConfigItem." + field
	}
	for _, iface := range s.meta(typeName) {
		if _, ok := s.preds[iface+"."+field]; ok {
			return iface + "." + field
		}
	}
	return typeName + "." + field
}

func (s batchSchema) isList(pred string) bool { return s.preds[pred] }

func (s batchSchema) field(typeName, field string) (kind, target string, ok bool) {
	for _, f := range s.h.sharedFields.Meta(typeName).Fields {
		if f.Name == field {
			return f.Kind, f.TypeName, true
		}
	}
	return "", "", false
}

func (s batchSchema) isLink(typeName, field string) bool {
	k, _, _ := s.field(typeName, field)
	return k == "OBJECT" || k == "INTERFACE"
}

// inverse is the far field of a @hasInverse pair, looked up on the declaring
// type first and then on each interface the type implements.
func (s batchSchema) inverse(typeName, field string) string {
	if far := s.h.sharedFields.InverseOf(s.ctx, typeName, field); far != "" {
		return far
	}
	for _, iface := range s.meta(typeName) {
		if far := s.h.sharedFields.InverseOf(s.ctx, iface, field); far != "" {
			return far
		}
	}
	return ""
}

// targetTypes are the concrete types a link field may point at.
func (s batchSchema) targetTypes(typeName, field string) []string {
	_, target, _ := s.field(typeName, field)
	if pt := s.h.sharedFields.Meta(target).PossibleTypes; len(pt) > 0 {
		return pt
	}
	return []string{target}
}

// concreteType resolves a link target's concrete type: from what is stored, or
// from the batch when the target is created in it.
func (s batchSchema) concreteType(n batchNode, created, typeName, field string) string {
	if created != "" {
		return created
	}
	for _, t := range n.Types {
		if t == "ConfigItem" {
			continue
		}
		if !s.h.sharedFields.Meta(t).IsInterface && len(s.h.sharedFields.Meta(t).Fields) > 0 {
			return t
		}
	}
	tt := s.targetTypes(typeName, field)
	return tt[0]
}

func (s batchSchema) dgraphTypes(typeName string) []string {
	out := append([]string{}, s.meta(typeName)...)
	return append(out, typeName)
}

func creatingType(items []batchItem, creating map[string]int, orbID string) string {
	if i, ok := creating[orbID]; ok {
		return items[i].Type
	}
	return ""
}

// dqlPredicates returns every DQL predicate with whether it is a list.
func dqlPredicates(ctx context.Context, base string) (map[string]bool, error) {
	raw, err := postDQL(ctx, base+"/query", "application/dql", []byte("schema {}"))
	if err != nil {
		return nil, err
	}
	var out struct {
		Data struct {
			Schema []struct {
				Predicate string `json:"predicate"`
				List      bool   `json:"list"`
			} `json:"schema"`
		} `json:"data"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, fmt.Errorf("decode DQL schema: %w", err)
	}
	preds := make(map[string]bool, len(out.Data.Schema))
	for _, p := range out.Data.Schema {
		preds[p.Predicate] = p.List
	}
	return preds, nil
}

// readBatchNodes reads the uid, types, version and the named uid predicates of
// every record in orbIDs.
func readBatchNodes(ctx context.Context, base string, orbIDs, uidPreds []string) (map[string]batchNode, error) {
	out := map[string]batchNode{}
	if len(orbIDs) == 0 {
		return out, nil
	}
	ids, _ := json.Marshal(orbIDs)
	var sel strings.Builder
	sel.WriteString("uid dgraph.type ConfigItem.orbId ConfigItem.version")
	sort.Strings(uidPreds)
	for _, p := range uidPreds {
		fmt.Fprintf(&sel, " %s { uid }", p)
	}
	q := fmt.Sprintf("{ n(func: eq(ConfigItem.orbId, %s)) { %s } }", ids, sel.String())
	raw, err := postDQL(ctx, base+"/query", "application/dql", []byte(q))
	if err != nil {
		return nil, err
	}
	var parsed struct {
		Data struct {
			N []map[string]any `json:"n"`
		} `json:"data"`
		Errors []struct {
			Message string `json:"message"`
		} `json:"errors"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return nil, fmt.Errorf("decode batch pre-read: %w", err)
	}
	if len(parsed.Errors) > 0 {
		return nil, fmt.Errorf("batch pre-read: %s", parsed.Errors[0].Message)
	}
	for _, row := range parsed.Data.N {
		orbID, _ := row["ConfigItem.orbId"].(string)
		n := batchNode{Edges: map[string][]string{}}
		n.UID, _ = row["uid"].(string)
		if v, ok := row["ConfigItem.version"].(float64); ok {
			n.Version = int(v)
		}
		if ts, ok := row["dgraph.type"].([]any); ok {
			for _, t := range ts {
				if s, ok := t.(string); ok {
					n.Types = append(n.Types, s)
				}
			}
		}
		for _, p := range uidPreds {
			switch v := row[p].(type) {
			case map[string]any:
				if u, ok := v["uid"].(string); ok {
					n.Edges[p] = []string{u}
				}
			case []any:
				for _, e := range v {
					if m, ok := e.(map[string]any); ok {
						if u, ok := m["uid"].(string); ok {
							n.Edges[p] = append(n.Edges[p], u)
						}
					}
				}
			}
		}
		out[orbID] = n
	}
	return out, nil
}

func postDQL(ctx context.Context, url, contentType string, body []byte) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("build DQL request: %w", err)
	}
	req.Header.Set("Content-Type", contentType)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("DQL request: %w", err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("read DQL response: %w", err)
	}
	if resp.StatusCode >= 300 {
		return nil, fmt.Errorf("DQL request %d: %s", resp.StatusCode, raw)
	}
	return raw, nil
}

func keys[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func dedupe(s []string) []string {
	seen := map[string]bool{}
	out := s[:0:0]
	for _, v := range s {
		if !seen[v] {
			seen[v] = true
			out = append(out, v)
		}
	}
	return out
}
