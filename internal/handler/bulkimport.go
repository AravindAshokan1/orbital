package handler

import (
	"bytes"
	"context"
	"encoding/csv"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"io"
	"log/slog"
	"maps"
	"math"
	"mime"
	"net/http"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/armada/orbital/ent"
	"github.com/armada/orbital/ent/user"
	"github.com/armada/orbital/internal/approval"
	"github.com/armada/orbital/internal/configitems"
	"github.com/armada/orbital/web"
	"github.com/labstack/echo/v4"
)

// bulkImportMaxRecords bounds one import's blast radius and review size.
const bulkImportMaxRecords = 5000

// BulkImport brings records an adopter already models elsewhere into one
// namespace: plan, then confirm. See docs/reference/BULK-IMPORT.md.
type BulkImport struct {
	gql      *GraphQL
	cr       *ChangeRequest // nil when change control is off
	db       *ent.Client
	logger   *slog.Logger
	basePath string
	planTmpl *template.Template
}

func NewBulkImport(gql *GraphQL, cr *ChangeRequest, db *ent.Client, logger *slog.Logger) *BulkImport {
	return &BulkImport{gql: gql, cr: cr, db: db, logger: logger,
		planTmpl: template.Must(template.ParseFS(web.Dir(), "templates/orbital/partials/bulk-import-plan.gohtml"))}
}

// SetBasePath sets the URL prefix the plan fragment's links and buttons use.
func (h *BulkImport) SetBasePath(bp string) { h.basePath = bp }

// bulkImportRequest is a bulk import: records in one namespace, in orbital's own types.
type bulkImportRequest struct {
	// Namespace every record belongs to.
	Namespace string `json:"namespace" validate:"required" example:"east"`
	// Records, each a `type` plus fields in orbital's schema. `orbId` is
	// optional: orbital builds it from the type's orbIdPattern. A link names its
	// target by `{"orbId": …}` or by `{"type": …}` plus the target's natural key.
	Records []map[string]any `json:"records" validate:"required"`

	csv bool // values arrived as CSV strings
}

// bulkImportChange is one field an update changes.
type bulkImportChange struct {
	Field  string `json:"field" example:"hostname"`
	Before any    `json:"before"`
	After  any    `json:"after"`
}

// bulkImportEntry is the plan for one record.
type bulkImportEntry struct {
	// Index is the record's position in the request.
	Index int    `json:"index" example:"0"`
	Type  string `json:"type" example:"Server"`
	// OrbID is the built id for a create, the stored id for an update.
	OrbID string `json:"orbId,omitempty" example:"east:server-ABC1234"`
	// Action is create, update, unchanged or refused.
	Action  string             `json:"action" example:"create" enums:"create,update,unchanged,refused"`
	Changes []bulkImportChange `json:"changes,omitempty"`
	// Reason says why a record is refused.
	Reason string `json:"reason,omitempty"`
}

// bulkImportPlan is what an import would do.
type bulkImportPlan struct {
	Namespace string `json:"namespace" example:"east"`
	Creates   int    `json:"creates" example:"2"`
	Updates   int    `json:"updates" example:"1"`
	Unchanged int    `json:"unchanged" example:"0"`
	Refused   int    `json:"refused" example:"0"`
	// ApprovalPolicy names the policy that covers the import, when one does.
	// Confirming then needs propose=true, or a role that may bypass it.
	ApprovalPolicy string `json:"approvalPolicy,omitempty" example:"east"`
	// CreatesNamespace is true when the namespace does not exist yet: confirming
	// creates it with the records.
	CreatesNamespace bool              `json:"createsNamespace" example:"false"`
	Records          []bulkImportEntry `json:"records"`
}

// bulkImportResponse is a plan, and what confirming it did.
type bulkImportResponse struct {
	Plan bulkImportPlan `json:"plan"`
	// Written is how many records were created or updated.
	Written int `json:"written" example:"3"`
	// ChangeRequest is the change request opened with propose=true.
	ChangeRequest string `json:"changeRequest,omitempty" example:"east-12"`
	// BypassedPolicy names the policy a privileged confirm bypassed.
	BypassedPolicy string `json:"bypassedPolicy,omitempty"`
}

// Import plans a bulk import, and with dryRun unset, confirms it.
//
// @Summary      Bulk import records into one namespace
// @Description  Plans every record as create, update, unchanged or refused. With `dryRun=true` nothing is written. Otherwise, when no record is refused, every create and update is written in ONE transaction — or, with `propose=true`, opened as one change request. Existing records are matched by natural key and keep their stored orbId; a new record's orbId is built from its type's orbIdPattern. Nothing is ever deleted; a missing field is unchanged and `null` clears it. A namespace that does not exist yet is created with the records; a new namespace's name must be an RFC 1123 label (lowercase letters, digits and hyphens). A created record that leaves out its DataCenter link is linked to the namespace's data center, and a second data center in a namespace is refused. At most 5,000 records. A dry run needs readonly; confirming needs dev. Besides JSON, the body may be `multipart/form-data` (fields `namespace` and `file`, a JSON or CSV file — what orbital's own UI sends) or `text/csv` with `?namespace=`. In CSV, each row is a record, a `type` column (or `?type=`) names its type, a dotted column such as `rack.name` is a link, and an empty cell is a missing field. With `HX-Request: true` the response is an HTML fragment, always 200.
// @Tags         bulk-import
// @Accept       json
// @Produce      json
// @Param        dryRun   query  bool               false  "Plan only; write nothing"
// @Param        propose  query  bool               false  "Open a change request instead of writing"
// @Param        body     body   bulkImportRequest  true   "Namespace and records"
// @Success      200  {object}  bulkImportResponse
// @Success      201  {object}  bulkImportResponse  "propose=true: change request opened"
// @Failure      400  {object}  errorResponse
// @Failure      403  {object}  errorResponse  "APPROVAL_REQUIRED: a policy covers the import"
// @Failure      409  {object}  errorResponse  "A record changed after it was read; nothing written"
// @Failure      422  {object}  bulkImportResponse  "A record is refused; nothing written"
// @Router       /api/v1/bulk-import [post]
func (h *BulkImport) Import(c echo.Context) error {
	dry, err := boolParam(c, "dryRun")
	if err != nil {
		return h.fail(c, http.StatusBadRequest, CodeBadUserInput, err.Error(), "")
	}
	propose, err := boolParam(c, "propose")
	if err != nil {
		return h.fail(c, http.StatusBadRequest, CodeBadUserInput, err.Error(), "")
	}
	req, err := readImportRequest(c)
	if err != nil {
		return h.fail(c, http.StatusBadRequest, CodeBadUserInput, err.Error(), "")
	}
	switch {
	case strings.TrimSpace(req.Namespace) == "":
		return h.fail(c, http.StatusBadRequest, CodeBadUserInput, "namespace is required", "")
	case len(req.Records) == 0:
		return h.fail(c, http.StatusBadRequest, CodeBadUserInput, "records is required", "")
	case len(req.Records) > bulkImportMaxRecords:
		return h.fail(c, http.StatusBadRequest, CodeBadUserInput,
			fmt.Sprintf("%d records is more than the %d one import may carry", len(req.Records), bulkImportMaxRecords),
			"Split the file into several imports.")
	}
	if dry {
		pl, _, err := h.plan(c.Request().Context(), req)
		if err != nil {
			if status, code, msg, hint, ok := batchErrorParts(err); ok {
				return h.fail(c, status, code, msg, hint)
			}
			return err
		}
		return h.respond(c, http.StatusOK, bulkImportResponse{Plan: pl}, true)
	}
	return RequireRole(h.db, user.RoleDev)(func(c echo.Context) error {
		return h.confirm(c, req, propose)
	})(c)
}

func (h *BulkImport) confirm(c echo.Context, req bulkImportRequest, propose bool) error {
	ctx := c.Request().Context()
	if propose && (!changeControlEnabled || h.cr == nil) {
		return h.fail(c, http.StatusBadRequest, CodeBadUserInput,
			"propose=true needs change control, which is switched off", "Confirm without propose to write directly.")
	}
	pl, planned, err := h.plan(ctx, req)
	if err != nil {
		if status, code, msg, hint, ok := batchErrorParts(err); ok {
			return h.fail(c, status, code, msg, hint)
		}
		return err
	}
	if pl.Refused > 0 {
		return h.respond(c, http.StatusUnprocessableEntity, bulkImportResponse{Plan: pl}, true)
	}
	if len(planned) == 0 {
		return h.respond(c, http.StatusOK, bulkImportResponse{Plan: pl}, true)
	}
	actor := actorFromContext(c)

	if propose {
		cs := &approval.Changeset{Namespace: req.Namespace}
		for _, p := range planned {
			cs.Changes = append(cs.Changes, p.change())
		}
		title := fmt.Sprintf("Bulk import: %d creates, %d updates", pl.Creates, pl.Updates)
		cr, verrs, err := h.cr.Create(ctx, actor, title, "", cs)
		if err != nil {
			return err
		}
		if len(verrs) > 0 {
			return h.failConfirm(c, pl, http.StatusUnprocessableEntity, CodeBadUserInput,
				"the change request was refused: "+verrs[0].Msg, verrs[0].Hint)
		}
		return h.respond(c, http.StatusCreated, bulkImportResponse{Plan: pl, ChangeRequest: crHumanID(cr)}, false)
	}

	items := make([]batchItem, len(planned))
	for i, p := range planned {
		items[i] = p.item
	}
	res, err := h.gql.writeBatch(ctx, batchRequest{
		Items: items, Actor: actor, Caller: resolveCallerRole(c, h.db), Gate: gateEnforce,
		Origin: originFromContext(c, "rest"), OpName: "BulkImport", Namespace: req.Namespace,
	})
	if err != nil {
		if status, code, msg, hint, ok := batchErrorParts(err); ok {
			return h.failConfirm(c, pl, status, code, msg, hint)
		}
		return err
	}
	return h.respond(c, http.StatusOK, bulkImportResponse{Plan: pl, Written: res.Written, BypassedPolicy: res.Bypassed}, false)
}

// batchErrorParts unpacks a refusal from writeBatch for the error envelope.
func batchErrorParts(err error) (status int, code, msg, hint string, ok bool) {
	var pe *preflightError
	if errors.As(err, &pe) {
		return pe.Status, pe.Code, pe.Message, pe.Hint, true
	}
	var ge *gatedError
	if errors.As(err, &ge) {
		hint := ge.Hint
		if ge.Code == CodeApprovalRequired {
			hint = "Confirm with propose=true to open a change request for this import."
		}
		return ge.Status, ge.Code, ge.Message, hint, true
	}
	return 0, "", "", "", false
}

// ---- HTML fragment (HX-Request) ----

// bulkImportView is the plan fragment orbital's own UI swaps in. An HTMX
// response is always 200, because HTMX does not swap an error status; JSON
// callers get the real status.
type bulkImportView struct {
	BasePath      string
	Namespace     string
	Plan          *bulkImportPlan
	Rows          []bulkImportRow
	Preview       bool
	ToWrite       int
	CanMutate     bool
	Written       int
	ChangeRequest string
	Error         *struct{ Message, Hint string }
	// ConfirmError is a refused confirm, shown where its button was.
	ConfirmError *struct{ Message, Hint string }
}

type bulkImportRow struct {
	Row     int
	Action  string
	Class   string
	Type    string
	OrbID   string
	Changes []string
	Reason  string
}

func isHX(c echo.Context) bool { return c.Request().Header.Get("HX-Request") == "true" }

func (h *BulkImport) respond(c echo.Context, status int, resp bulkImportResponse, preview bool) error {
	if !isHX(c) {
		return c.JSON(status, resp)
	}
	return h.fragment(c, h.view(c, resp, preview))
}

// failConfirm refuses a confirm. In the UI the plan stays, with the refusal
// where its button was.
func (h *BulkImport) failConfirm(c echo.Context, pl bulkImportPlan, status int, code, msg, hint string) error {
	if !isHX(c) {
		return writeError(c, status, code, msg, hint)
	}
	if code == CodeApprovalRequired {
		hint = "Preview again to propose this import as a change request."
	}
	v := h.view(c, bulkImportResponse{Plan: pl}, false)
	v.ConfirmError = &struct{ Message, Hint string }{msg, hint}
	return h.fragment(c, v)
}

func (h *BulkImport) view(c echo.Context, resp bulkImportResponse, preview bool) bulkImportView {
	pl := resp.Plan
	v := bulkImportView{BasePath: h.basePath, Namespace: pl.Namespace, Plan: &pl, Preview: preview && resp.Written == 0,
		ToWrite: pl.Creates + pl.Updates, CanMutate: h.canMutate(c), Written: resp.Written, ChangeRequest: resp.ChangeRequest}
	for _, e := range pl.Records {
		r := bulkImportRow{Row: e.Index + 1, Action: e.Action, Type: e.Type, OrbID: e.OrbID, Reason: e.Reason}
		if resp.Written > 0 && (e.Action == "create" || e.Action == "update") {
			r.Action = e.Action + "d"
		}
		switch e.Action {
		case "create":
			r.Class = "has-text-success"
		case "update":
			r.Class = "has-text-info"
		case "refused":
			r.Class = "has-text-danger"
		default:
			r.Class = "has-text-grey"
		}
		for _, ch := range e.Changes {
			r.Changes = append(r.Changes, fmt.Sprintf("%s: %s → %s", ch.Field, displayValue(ch.Before), displayValue(ch.After)))
		}
		v.Rows = append(v.Rows, r)
	}
	return v
}

func (h *BulkImport) fail(c echo.Context, status int, code, msg, hint string) error {
	if !isHX(c) {
		return writeError(c, status, code, msg, hint)
	}
	return h.fragment(c, bulkImportView{BasePath: h.basePath, Error: &struct{ Message, Hint string }{msg, hint}})
}

func (h *BulkImport) fragment(c echo.Context, v bulkImportView) error {
	c.Response().Header().Set("Content-Type", "text/html; charset=utf-8")
	return renderHTML(c, h.planTmpl, "", v)
}

func (h *BulkImport) canMutate(c echo.Context) bool {
	cr := resolveCallerRole(c, h.db)
	return cr.NoAuthz || RoleAtLeast(cr.Role, user.RoleDev)
}

// displayValue renders a plan value for a person: a link as its orbId.
func displayValue(v any) string {
	switch x := v.(type) {
	case nil:
		return "—"
	case map[string]any:
		if id, ok := x["orbId"].(string); ok {
			return id
		}
	case []any:
		parts := make([]string, 0, len(x))
		for _, e := range x {
			parts = append(parts, displayValue(e))
		}
		return strings.Join(parts, ", ")
	case string:
		return x
	}
	raw, _ := json.Marshal(v)
	return string(raw)
}

// ---- reading the request ----

// readImportRequest reads JSON, a multipart upload (a JSON or CSV file, as
// orbital's own UI sends), or a CSV body.
func readImportRequest(c echo.Context) (bulkImportRequest, error) {
	mediaType, _, _ := mime.ParseMediaType(c.Request().Header.Get(echo.HeaderContentType))
	switch mediaType {
	case "multipart/form-data":
		fh, err := c.FormFile("file")
		if err != nil {
			return bulkImportRequest{}, fmt.Errorf("choose a file to import")
		}
		f, err := fh.Open()
		if err != nil {
			return bulkImportRequest{}, fmt.Errorf("read the uploaded file: %w", err)
		}
		defer f.Close()
		data, err := io.ReadAll(f)
		if err != nil {
			return bulkImportRequest{}, fmt.Errorf("read the uploaded file: %w", err)
		}
		req := bulkImportRequest{Namespace: c.FormValue("namespace")}
		if looksLikeCSV(fh.Filename, fh.Header.Get(echo.HeaderContentType), data) {
			req.Records, err = parseImportCSV(bytes.NewReader(data), c.FormValue("type"))
			req.csv = true
			return req, err
		}
		recs, ns, err := parseImportJSON(data)
		if req.Namespace == "" {
			req.Namespace = ns
		}
		req.Records = recs
		return req, err
	case "text/csv":
		recs, err := parseImportCSV(c.Request().Body, c.QueryParam("type"))
		return bulkImportRequest{Namespace: c.QueryParam("namespace"), Records: recs, csv: true}, err
	}
	var req bulkImportRequest
	if err := json.NewDecoder(c.Request().Body).Decode(&req); err != nil {
		return req, fmt.Errorf("the body is not a valid bulk import: %w", err)
	}
	return req, nil
}

func looksLikeCSV(name, contentType string, data []byte) bool {
	if strings.HasSuffix(strings.ToLower(name), ".csv") || strings.HasPrefix(contentType, "text/csv") {
		return true
	}
	t := bytes.TrimSpace(bytes.TrimPrefix(data, []byte("\xef\xbb\xbf")))
	return len(t) > 0 && t[0] != '{' && t[0] != '['
}

// parseImportJSON reads an array of records, or an object carrying `records`
// and optionally `namespace`.
func parseImportJSON(data []byte) ([]map[string]any, string, error) {
	t := bytes.TrimSpace(data)
	if len(t) > 0 && t[0] == '[' {
		var recs []map[string]any
		if err := json.Unmarshal(t, &recs); err != nil {
			return nil, "", fmt.Errorf("the file is not valid JSON: %w", err)
		}
		return recs, "", nil
	}
	var req bulkImportRequest
	if err := json.Unmarshal(t, &req); err != nil {
		return nil, "", fmt.Errorf("the file is not valid JSON: %w", err)
	}
	return req.Records, req.Namespace, nil
}

// parseImportCSV reads one record per row. The header names fields; a dotted
// column (`rack.name`) builds a link object; an empty cell is a missing field.
// A `type` column, or defaultType, names each row's type. Values stay strings
// and are converted against the schema when planned.
func parseImportCSV(r io.Reader, defaultType string) ([]map[string]any, error) {
	cr := csv.NewReader(r)
	cr.FieldsPerRecord = -1
	cr.TrimLeadingSpace = true
	rows, err := cr.ReadAll()
	if err != nil {
		return nil, fmt.Errorf("the file is not valid CSV: %w", err)
	}
	if len(rows) == 0 {
		return nil, fmt.Errorf("the CSV is empty")
	}
	header := rows[0]
	if len(header) > 0 {
		header[0] = strings.TrimPrefix(header[0], "\ufeff")
	}
	for i := range header {
		header[i] = strings.TrimSpace(header[i])
	}
	var out []map[string]any
	for _, row := range rows[1:] {
		rec := map[string]any{}
		for i, cell := range row {
			v := strings.TrimSpace(cell)
			if v == "" || i >= len(header) || header[i] == "" {
				continue
			}
			setPath(rec, strings.Split(header[i], "."), v)
		}
		if len(rec) == 0 {
			continue
		}
		if _, ok := rec["type"]; !ok && defaultType != "" {
			rec["type"] = defaultType
		}
		out = append(out, rec)
	}
	return out, nil
}

func setPath(m map[string]any, segs []string, v string) {
	for _, s := range segs[:len(segs)-1] {
		child, ok := m[s].(map[string]any)
		if !ok {
			child = map[string]any{}
			m[s] = child
		}
		m = child
	}
	m[segs[len(segs)-1]] = v
}

func boolParam(c echo.Context, name string) (bool, error) {
	v := c.QueryParam(name)
	if v == "" {
		return false, nil
	}
	b, err := strconv.ParseBool(v)
	if err != nil {
		return false, fmt.Errorf("%s must be true or false, got %q", name, v)
	}
	return b, nil
}

// ---- planning ----

// importNode is a record as the planner sees it, stored or in the file. A link
// element is a resolved orbId (string) or an unresolved link object (map).
type importNode struct {
	Type   string
	OrbID  string // stored id; for a file record, the supplied one
	UID    string
	Ver    int
	Values map[string]any
	Links  map[string][]any
}

// plannedRecord is a create or update ready to write.
type plannedRecord struct {
	item batchItem
}

func (p plannedRecord) change() approval.ChangeItem {
	set := map[string]any{}
	for k, v := range p.item.Scalars {
		set[k] = v
	}
	for k, targets := range p.item.Links {
		if len(targets) == 1 {
			set[k] = map[string]any{"orbId": targets[0]}
			continue
		}
		list := make([]any, len(targets))
		for i, t := range targets {
			list[i] = map[string]any{"orbId": t}
		}
		set[k] = list
	}
	ci := approval.ChangeItem{OrbID: p.item.OrbID, Type: p.item.Type, Set: set, Clear: p.item.Clear}
	if p.item.Create {
		ci.Op = approval.OpUpsert
	} else {
		ci.Op = approval.OpUpdate
		v := p.item.Version
		ci.Version = &v
	}
	return ci
}

// linkField reports whether a field links to another ConfigItem. DGraph also
// generates object-typed aggregate fields (`nodesAggregate`), which are not links.
func linkField(f configitems.DerivedField, known map[string]bool, meta func(string) configitems.TypeInfo) bool {
	if f.Kind != "OBJECT" && f.Kind != "INTERFACE" {
		return false
	}
	return known[f.TypeName] || len(meta(f.TypeName).PossibleTypes) > 0
}

// objectField reports an object-typed field that is not a link: skipped.
func objectField(f configitems.DerivedField) bool { return f.Kind == "OBJECT" || f.Kind == "INTERFACE" }

// systemFields are stamped by orbital and refused in a record.
var systemFields = map[string]bool{
	"id": true, "namespace": true, "version": true,
	"createdBy": true, "createdAt": true, "updatedBy": true, "updatedAt": true,
}

type planner struct {
	ns      string
	csv     bool
	known   map[string]bool
	meta    func(string) configitems.TypeInfo
	enums   map[string]map[string]bool
	stored  map[string]*importNode   // stored orbId -> record
	byBuilt map[string][]*importNode // type + "\x00" + built id -> stored records
	file    []*importNode
	fileIDs map[string]int // final orbId -> file index
	fileKey map[string]int // type + "\x00" + built id -> file index
	// final is each file record's settled orbId, once matching has run: a link
	// to a record in the file must point at the id it will be written under,
	// which for a matched record is the STORED id, not the built one.
	final []string
	// dataCenter is the namespace's one DataCenter, linked to a created record
	// that leaves its DataCenter link out; empty when there is not exactly one.
	dataCenter string
}

func (h *BulkImport) plan(ctx context.Context, req bulkImportRequest) (bulkImportPlan, []plannedRecord, error) {
	pl := bulkImportPlan{Namespace: req.Namespace, Records: make([]bulkImportEntry, len(req.Records))}
	sf := h.gql.sharedFields
	if sf == nil {
		return pl, nil, fmt.Errorf("bulk import: schema metadata is unavailable")
	}
	typeNames, err := sf.TypeNames(ctx)
	if err != nil {
		return pl, nil, fmt.Errorf("read the schema's types: %w", err)
	}
	enums, err := enumValues(ctx, h.gql.dgraphURL)
	if err != nil {
		return pl, nil, err
	}
	known := map[string]bool{}
	for _, t := range typeNames {
		known[t] = true
	}
	stored, err := loadNamespace(ctx, h.gql.dgraphURL, req.Namespace, typeNames, known, sf.Meta)
	if err != nil {
		return pl, nil, err
	}
	exists, err := namespaceExists(ctx, h.gql.dgraphURL, req.Namespace)
	if err != nil {
		return pl, nil, err
	}
	pl.CreatesNamespace = !exists
	if !exists && len(stored) == 0 && !namespaceNameRe.MatchString(req.Namespace) {
		return pl, nil, &preflightError{Status: http.StatusBadRequest, Code: CodeBadUserInput,
			Message: fmt.Sprintf("%q is not a valid name for a new namespace", req.Namespace),
			Hint:    "Use lowercase letters, digits and hyphens, starting and ending with a letter or digit, at most 63 characters."}
	}

	p := &planner{ns: req.Namespace, csv: req.csv, known: known, meta: sf.Meta, enums: enums, stored: map[string]*importNode{},
		byBuilt: map[string][]*importNode{}, fileIDs: map[string]int{}, fileKey: map[string]int{}}
	for _, n := range stored {
		p.stored[n.OrbID] = n
	}
	for _, n := range stored {
		if id, ok := p.identity(n, 0); ok {
			k := n.Type + "\x00" + id
			p.byBuilt[k] = append(p.byBuilt[k], n)
		}
	}

	// Parse and validate every record.
	reasons := make([]string, len(req.Records))
	for i, rec := range req.Records {
		n, why := p.parse(rec, known)
		p.file = append(p.file, n)
		reasons[i] = why
		if n != nil && n.OrbID != "" && why == "" {
			p.fileIDs[n.OrbID] = i
		}
	}

	// Identify each record twice: the second pass can follow links to records
	// the first pass identified.
	built := make([]string, len(p.file))
	for pass := 0; pass < 2; pass++ {
		for i, n := range p.file {
			if reasons[i] != "" || built[i] != "" {
				continue
			}
			if id, ok := p.identity(n, 0); ok {
				built[i] = id
				p.fileKey[n.Type+"\x00"+id] = i
			}
		}
	}

	// Match against what is stored, and settle each record's orbId.
	final := make([]string, len(p.file))
	p.final = final
	matched := make([]*importNode, len(p.file))
	for i, n := range p.file {
		if reasons[i] != "" {
			continue
		}
		final[i], matched[i], reasons[i] = p.match(n, built[i])
		if reasons[i] == "" {
			if j, dup := p.fileIDs[final[i]]; dup && j != i && j < i {
				reasons[i] = fmt.Sprintf("same record as record %d (%s)", j, final[i])
				continue
			}
			p.fileIDs[final[i]] = i
		}
	}

	p.refuseSecondDataCenter(matched, reasons)
	p.dataCenter = p.namespaceDataCenter(reasons)

	var planned []plannedRecord
	for i, n := range p.file {
		e := &pl.Records[i]
		e.Index = i
		if n != nil {
			e.Type = n.Type
		}
		e.OrbID = final[i]
		if reasons[i] != "" {
			e.Action, e.Reason = "refused", reasons[i]
			continue
		}
		item, changes, why := p.diff(n, final[i], matched[i], reasons)
		if why != "" {
			e.Action, e.Reason = "refused", why
			continue
		}
		e.Changes = changes
		switch {
		case item == nil:
			e.Action = "unchanged"
		case item.Create:
			e.Action = "create"
			planned = append(planned, plannedRecord{item: *item})
		default:
			e.Action = "update"
			planned = append(planned, plannedRecord{item: *item})
		}
	}
	for _, e := range pl.Records {
		switch e.Action {
		case "create":
			pl.Creates++
		case "update":
			pl.Updates++
		case "unchanged":
			pl.Unchanged++
		default:
			pl.Refused++
		}
	}
	if pl.Refused > 0 {
		planned = nil
	}

	if changeControlEnabled && h.gql.db != nil && len(planned) > 0 {
		types := map[string]bool{}
		for _, r := range planned {
			types[r.item.Type] = true
		}
		pol, err := h.gql.matchingPolicy(ctx, []string{req.Namespace}, keys(types))
		if err != nil {
			return pl, nil, err
		}
		if pol != nil {
			pl.ApprovalPolicy = policyName(pol)
		}
	}
	return pl, planned, nil
}

func policyName(p *ent.ApprovalPolicy) string {
	if p.Namespace != "" {
		return p.Namespace
	}
	return "global"
}

// parse validates one record's shape and values against the schema.
func (p *planner) parse(rec map[string]any, known map[string]bool) (*importNode, string) {
	typ, _ := rec["type"].(string)
	if typ == "" {
		return nil, "type is required"
	}
	meta := p.meta(typ)
	if !known[typ] || meta.IsInterface || len(meta.Fields) == 0 {
		return &importNode{Type: typ}, fmt.Sprintf("%s is not a ConfigItem type in the deployed schema", typ)
	}
	n := &importNode{Type: typ, Values: map[string]any{}, Links: map[string][]any{}}
	if v, ok := rec["orbId"]; ok {
		s, ok := v.(string)
		if !ok || s == "" {
			return n, "orbId must be a non-empty string"
		}
		if ns, _, _ := strings.Cut(s, ":"); ns != p.ns {
			return n, fmt.Sprintf("orbId %s is not in namespace %s", s, p.ns)
		}
		n.OrbID = s
	}
	fields := map[string]configitems.DerivedField{}
	for _, f := range meta.Fields {
		if objectField(f) && !linkField(f, p.known, p.meta) {
			continue
		}
		fields[f.Name] = f
	}
	names := make([]string, 0, len(rec))
	for k := range rec {
		names = append(names, k)
	}
	sort.Strings(names)
	for _, k := range names {
		if k == "type" || k == "orbId" {
			continue
		}
		v := rec[k]
		if systemFields[k] {
			return n, fmt.Sprintf("%s is set by orbital and may not be imported", k)
		}
		f, ok := fields[k]
		if !ok {
			return n, fmt.Sprintf("%s is not a field of %s", k, typ)
		}
		if v == nil {
			if f.NonNull {
				return n, fmt.Sprintf("%s is required and cannot be cleared", k)
			}
			if f.Kind == "OBJECT" || f.Kind == "INTERFACE" {
				n.Links[k] = nil
			} else {
				n.Values[k] = nil
			}
			continue
		}
		if f.Kind == "OBJECT" || f.Kind == "INTERFACE" {
			links, why := p.parseLinks(f, v)
			if why != "" {
				return n, why
			}
			n.Links[k] = links
			continue
		}
		val, why := p.parseScalar(f, v)
		if why != "" {
			return n, why
		}
		n.Values[k] = val
	}
	return n, ""
}

func (p *planner) parseLinks(f configitems.DerivedField, v any) ([]any, string) {
	var raw []any
	if f.IsList {
		list, ok := v.([]any)
		if !ok {
			return nil, fmt.Sprintf("%s is a list of links", f.Name)
		}
		raw = list
	} else {
		raw = []any{v}
	}
	out := make([]any, 0, len(raw))
	for _, e := range raw {
		m, ok := e.(map[string]any)
		if !ok || len(m) == 0 {
			return nil, fmt.Sprintf("%s must name its target by orbId, or by type and natural key", f.Name)
		}
		if id, ok := m["orbId"].(string); ok {
			if ns, _, _ := strings.Cut(id, ":"); ns != p.ns {
				return nil, fmt.Sprintf("%s links to %s, which is in another namespace", f.Name, id)
			}
		}
		out = append(out, m)
	}
	return out, ""
}

func (p *planner) parseScalar(f configitems.DerivedField, v any) (any, string) {
	if f.IsList {
		list, ok := v.([]any)
		if !ok {
			return nil, fmt.Sprintf("%s is a list", f.Name)
		}
		out := make([]any, len(list))
		for i, e := range list {
			val, why := p.scalarValue(f, e)
			if why != "" {
				return nil, why
			}
			out[i] = val
		}
		return out, ""
	}
	return p.scalarValue(f, v)
}

func (p *planner) scalarValue(f configitems.DerivedField, v any) (any, string) {
	bad := func(want string) (any, string) { return nil, fmt.Sprintf("%s must be %s", f.Name, want) }
	if s, ok := v.(string); ok && p.csv {
		v = csvValue(f.TypeName, s)
	}
	if f.Kind == "ENUM" {
		s, ok := v.(string)
		if !ok {
			return bad("a " + f.TypeName + " value")
		}
		if allowed := p.enums[f.TypeName]; allowed != nil && !allowed[s] {
			return nil, fmt.Sprintf("%s is not a %s value", s, f.TypeName)
		}
		return s, ""
	}
	switch f.TypeName {
	case "String", "ID":
		if s, ok := v.(string); ok {
			return s, ""
		}
		return bad("a string")
	case "Int", "Int64":
		if x, ok := v.(float64); ok && x == math.Trunc(x) {
			return int64(x), ""
		}
		return bad("a whole number")
	case "Float":
		if x, ok := v.(float64); ok {
			return x, ""
		}
		return bad("a number")
	case "Boolean":
		if b, ok := v.(bool); ok {
			return b, ""
		}
		return bad("true or false")
	case "DateTime":
		if s, ok := v.(string); ok {
			if _, err := time.Parse(time.RFC3339, s); err == nil {
				return s, ""
			}
		}
		return bad("an RFC 3339 timestamp")
	}
	return v, ""
}

// csvValue converts a CSV cell to the JSON type a field expects. A cell that
// does not parse stays a string, and validation refuses it by name.
func csvValue(typeName, s string) any {
	switch typeName {
	case "Int", "Int64", "Float":
		if x, err := strconv.ParseFloat(s, 64); err == nil {
			return x
		}
	case "Boolean":
		if b, err := strconv.ParseBool(s); err == nil {
			return b
		}
	}
	return s
}

// identity builds a node's orbId from its type's orbIdPattern.
func (p *planner) identity(n *importNode, depth int) (string, bool) {
	if n == nil || depth > 4 {
		return "", false
	}
	meta := p.meta(n.Type)
	id, err := configitems.ConstructOrbID(p.ns, configitems.OrbIDTypeFor(n.Type, meta.Doc), meta.OrbIDPattern,
		func(path string) (string, bool) { return p.resolve(n, strings.Split(path, "."), depth) })
	return id, err == nil
}

// resolve reads a pattern path from a node, following links.
func (p *planner) resolve(n *importNode, segs []string, depth int) (string, bool) {
	if len(segs) == 1 {
		return keyString(n.Values[segs[0]])
	}
	links := n.Links[segs[0]]
	if len(links) == 0 {
		return "", false
	}
	switch l := links[0].(type) {
	case string:
		if t := p.lookup(l); t != nil {
			return p.resolve(t, segs[1:], depth+1)
		}
	case map[string]any:
		ln := p.linkNode(n.Type, segs[0], l)
		if v, ok := p.resolve(ln, segs[1:], depth+1); ok {
			return v, true
		}
		if target, why := p.resolveLink(n.Type, segs[0], l, depth+1); why == "" {
			if t := p.lookup(target); t != nil {
				return p.resolve(t, segs[1:], depth+1)
			}
		}
	}
	return "", false
}

// lookup finds a record by its final orbId: in the file, then stored.
func (p *planner) lookup(orbID string) *importNode {
	if i, ok := p.fileIDs[orbID]; ok {
		return p.file[i]
	}
	return p.stored[orbID]
}

// linkNode turns a link object into a node, typed by its `type` or the field.
func (p *planner) linkNode(ownerType, field string, l map[string]any) *importNode {
	n := &importNode{Values: map[string]any{}, Links: map[string][]any{}}
	n.Type, _ = l["type"].(string)
	target := ""
	for _, f := range p.meta(ownerType).Fields {
		if f.Name == field {
			target = f.TypeName
		}
	}
	if n.Type == "" {
		n.Type = target
	}
	for k, v := range l {
		switch vv := v.(type) {
		case map[string]any:
			n.Links[k] = []any{vv}
		case []any:
			n.Links[k] = vv
		default:
			if k != "type" {
				n.Values[k] = v
			}
		}
	}
	return n
}

// resolveLink finds the orbId a link object names.
func (p *planner) resolveLink(ownerType, field string, l map[string]any, depth int) (string, string) {
	if id, ok := l["orbId"].(string); ok {
		if p.lookup(id) == nil {
			return "", fmt.Sprintf("%s links to %s, which does not exist", field, id)
		}
		return id, ""
	}
	ln := p.linkNode(ownerType, field, l)
	if meta := p.meta(ln.Type); meta.IsInterface || len(meta.Fields) == 0 {
		return "", fmt.Sprintf("%s must name the concrete type of its target", field)
	}
	built, ok := p.identity(ln, depth)
	if !ok {
		return "", fmt.Sprintf("%s does not carry its target's natural key", field)
	}
	k := ln.Type + "\x00" + built
	if i, ok := p.fileKey[k]; ok {
		switch {
		case p.final != nil && p.final[i] != "":
			return p.final[i], ""
		case p.file[i].OrbID != "":
			return p.file[i].OrbID, ""
		}
		return built, ""
	}
	switch m := p.byBuilt[k]; len(m) {
	case 1:
		return m[0].OrbID, ""
	case 0:
		if p.stored[built] != nil {
			return built, ""
		}
		return "", fmt.Sprintf("%s links to %s, which does not exist", field, built)
	default:
		return "", fmt.Sprintf("%s matches %d records (%s)", field, len(m), orbIDsOf(m))
	}
}

// match settles a record's orbId against what is stored.
func (p *planner) match(n *importNode, built string) (string, *importNode, string) {
	meta := p.meta(n.Type)
	external := len(meta.OrbIDPattern) > 0 && meta.OrbIDPattern[0].External
	if external {
		if n.OrbID == "" {
			return "", nil, fmt.Sprintf("%s's orbId is assigned elsewhere, so the record must carry it", n.Type)
		}
		return n.OrbID, p.stored[n.OrbID], ""
	}
	if built == "" {
		return "", nil, "missing natural key: " + p.missingKey(n)
	}
	cands := p.byBuilt[n.Type+"\x00"+built]
	if len(cands) > 1 {
		return "", nil, fmt.Sprintf("matches %d existing records (%s)", len(cands), orbIDsOf(cands))
	}
	if n.OrbID != "" {
		if len(cands) == 1 && cands[0].OrbID != n.OrbID {
			return "", nil, fmt.Sprintf("orbId %s does not match the stored record %s", n.OrbID, cands[0].OrbID)
		}
		if s := p.stored[n.OrbID]; s != nil {
			if s.Type != n.Type {
				return "", nil, fmt.Sprintf("orbId %s already belongs to a %s", n.OrbID, s.Type)
			}
			return n.OrbID, s, ""
		}
		if n.OrbID != built {
			return "", nil, fmt.Sprintf("orbId %s does not match the expected %s", n.OrbID, built)
		}
		return built, nil, ""
	}
	if len(cands) == 1 {
		return cands[0].OrbID, cands[0], ""
	}
	if s := p.stored[built]; s != nil {
		if s.Type != n.Type {
			return "", nil, fmt.Sprintf("orbId %s already belongs to a %s", built, s.Type)
		}
		return built, s, ""
	}
	return built, nil, ""
}

// refuseSecondDataCenter refuses creating a DataCenter in a namespace that
// already holds one, stored or created earlier in the file.
func (p *planner) refuseSecondDataCenter(matched []*importNode, reasons []string) {
	held := ""
	for _, id := range slices.Sorted(maps.Keys(p.stored)) {
		if n := p.stored[id]; n.Type == "DataCenter" {
			held = fmt.Sprintf("namespace %s already holds data center %v", p.ns, n.Values["name"])
			break
		}
	}
	for i, n := range p.file {
		if reasons[i] != "" || n == nil || n.Type != "DataCenter" || matched[i] != nil {
			continue
		}
		if held != "" {
			reasons[i] = held + "; one namespace holds one DataCenter"
			continue
		}
		held = fmt.Sprintf("record %d already creates data center %v", i, n.Values["name"])
	}
}

// namespaceDataCenter returns the orbId of the namespace's DataCenter, stored or
// created by this file, or "" when there is not exactly one.
func (p *planner) namespaceDataCenter(reasons []string) string {
	ids := map[string]bool{}
	for id, n := range p.stored {
		if n.Type == "DataCenter" {
			ids[id] = true
		}
	}
	for i, n := range p.file {
		if n != nil && n.Type == "DataCenter" && reasons[i] == "" && p.final[i] != "" {
			ids[p.final[i]] = true
		}
	}
	if len(ids) != 1 {
		return ""
	}
	for id := range ids {
		return id
	}
	return ""
}

// missingKey names the natural-key fields a record lacks.
func (p *planner) missingKey(n *importNode) string {
	var miss []string
	for _, pat := range p.meta(n.Type).OrbIDPattern {
		for _, path := range pat.Paths() {
			if path == "type" {
				continue
			}
			if _, ok := p.resolve(n, strings.Split(path, "."), 0); !ok {
				miss = append(miss, path)
			}
		}
		if len(miss) > 0 {
			break
		}
	}
	return strings.Join(miss, ", ")
}

// diff turns a matched record into a create or update, or nil if unchanged.
func (p *planner) diff(n *importNode, orbID string, stored *importNode, reasons []string) (*batchItem, []bulkImportChange, string) {
	meta := p.meta(n.Type)
	links := map[string][]string{}
	lnames := make([]string, 0, len(n.Links))
	for k := range n.Links {
		lnames = append(lnames, k)
	}
	sort.Strings(lnames)
	for _, k := range lnames {
		for _, l := range n.Links[k] {
			m, _ := l.(map[string]any)
			target, why := p.resolveLink(n.Type, k, m, 0)
			if why != "" {
				return nil, nil, why
			}
			if i, ok := p.fileIDs[target]; ok && reasons[i] != "" {
				return nil, nil, fmt.Sprintf("%s links to record %d, which is refused", k, i)
			}
			links[k] = append(links[k], target)
		}
	}

	if stored == nil {
		for _, f := range meta.Fields {
			if _, named := n.Links[f.Name]; !named && f.TypeName == "DataCenter" && !f.IsList && p.dataCenter != "" {
				links[f.Name] = []string{p.dataCenter}
			}
		}
		for _, f := range meta.Fields {
			if !f.NonNull || systemFields[f.Name] || f.Name == "orbId" {
				continue
			}
			if v, ok := n.Values[f.Name]; ok && v != nil {
				continue
			}
			if len(links[f.Name]) > 0 {
				continue
			}
			return nil, nil, fmt.Sprintf("%s is required", f.Name)
		}
		item := &batchItem{Create: true, Type: n.Type, OrbID: orbID, Scalars: map[string]any{}, Links: map[string][]string{}}
		for k, v := range n.Values {
			if v != nil {
				item.Scalars[k] = v
			}
		}
		for k, t := range links {
			if len(t) > 0 {
				item.Links[k] = t
			}
		}
		return item, nil, ""
	}

	item := &batchItem{Type: n.Type, OrbID: orbID, Version: stored.Ver, Scalars: map[string]any{},
		Links: map[string][]string{}, Before: map[string]any{}}
	var changes []bulkImportChange
	vnames := make([]string, 0, len(n.Values))
	for k := range n.Values {
		vnames = append(vnames, k)
	}
	sort.Strings(vnames)
	for _, k := range vnames {
		v, cur := n.Values[k], stored.Values[k]
		if importSameValue(v, cur) {
			continue
		}
		if v == nil {
			item.Clear = append(item.Clear, k)
		} else {
			item.Scalars[k] = v
		}
		item.Before[k] = cur
		changes = append(changes, bulkImportChange{Field: k, Before: cur, After: v})
	}
	for _, k := range lnames {
		cur := stored.Links[k]
		curIDs := make([]string, 0, len(cur))
		for _, c := range cur {
			if s, ok := c.(string); ok {
				curIDs = append(curIDs, s)
			}
		}
		if n.Links[k] == nil { // null: clear the link
			if len(curIDs) > 0 {
				item.Clear = append(item.Clear, k)
				item.Before[k] = linkValue(curIDs)
				changes = append(changes, bulkImportChange{Field: k, Before: linkValue(curIDs), After: nil})
			}
			continue
		}
		var add []string
		for _, t := range links[k] {
			if !slices.Contains(curIDs, t) {
				add = append(add, t)
			}
		}
		if len(add) == 0 {
			continue
		}
		isList := false
		for _, f := range meta.Fields {
			if f.Name == k {
				isList = f.IsList
			}
		}
		item.Links[k] = add
		item.Before[k] = linkValue(curIDs)
		after := linkValue(add)
		if isList {
			after = linkValue(append(append([]string{}, curIDs...), add...))
		}
		changes = append(changes, bulkImportChange{Field: k, Before: linkValue(curIDs), After: after})
	}
	if len(changes) == 0 {
		return nil, nil, ""
	}
	return item, changes, ""
}

func linkValue(ids []string) any {
	switch len(ids) {
	case 0:
		return nil
	case 1:
		return map[string]any{"orbId": ids[0]}
	}
	out := make([]any, len(ids))
	for i, id := range ids {
		out[i] = map[string]any{"orbId": id}
	}
	return out
}

func orbIDsOf(ns []*importNode) string {
	ids := make([]string, len(ns))
	for i, n := range ns {
		ids[i] = n.OrbID
	}
	sort.Strings(ids)
	return strings.Join(ids, ", ")
}

func keyString(v any) (string, bool) {
	switch x := v.(type) {
	case string:
		return x, x != ""
	case float64:
		return strconv.FormatFloat(x, 'f', -1, 64), true
	case int64:
		return strconv.FormatInt(x, 10), true
	case bool:
		return strconv.FormatBool(x), true
	}
	return "", false
}

// sameValue compares an imported value with a stored one: numbers by value,
// timestamps by instant.
func importSameValue(a, b any) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	if as, ok := a.(string); ok {
		if bs, ok := b.(string); ok {
			ta, ea := time.Parse(time.RFC3339, as)
			tb, eb := time.Parse(time.RFC3339, bs)
			if ea == nil && eb == nil {
				return ta.Equal(tb)
			}
			return as == bs
		}
	}
	norm := func(v any) []byte {
		if i, ok := v.(int64); ok {
			v = float64(i)
		}
		raw, _ := json.Marshal(v)
		return raw
	}
	return bytes.Equal(norm(a), norm(b))
}

// ---- reading ----

// loadNamespace reads every ConfigItem in a namespace: scalars, and each link
// as the target's orbId.
func loadNamespace(ctx context.Context, dgraphURL, ns string, typeNames []string, known map[string]bool, meta func(string) configitems.TypeInfo) ([]*importNode, error) {
	var q strings.Builder
	q.WriteString("query($ns: String!) {")
	var aliases []string
	for i, t := range typeNames {
		m := meta(t)
		if m.IsInterface || len(m.Fields) == 0 {
			continue
		}
		alias := fmt.Sprintf("t%d", i)
		aliases = append(aliases, alias+"\x00"+t)
		fmt.Fprintf(&q, " %s: query%s(filter: {namespace: {eq: $ns}}) { id orbId version", alias, t)
		for _, f := range m.Fields {
			if f.Name == "id" || f.Name == "orbId" || f.Name == "version" {
				continue
			}
			if objectField(f) {
				if linkField(f, known, meta) {
					fmt.Fprintf(&q, " %s { ... on ConfigItem { orbId } }", f.Name)
				}
			} else {
				fmt.Fprintf(&q, " %s", f.Name)
			}
		}
		q.WriteString(" }")
	}
	q.WriteString(" }")
	data, err := postGraphQL(ctx, dgraphURL, q.String(), map[string]any{"ns": ns})
	if err != nil {
		return nil, fmt.Errorf("read namespace %s: %w", ns, err)
	}
	var out []*importNode
	for _, a := range aliases {
		alias, t, _ := strings.Cut(a, "\x00")
		rows, _ := data[alias].([]any)
		m := meta(t)
		for _, r := range rows {
			row, _ := r.(map[string]any)
			n := &importNode{Type: t, Values: map[string]any{}, Links: map[string][]any{}}
			n.OrbID, _ = row["orbId"].(string)
			n.UID, _ = row["id"].(string)
			if v, ok := row["version"].(float64); ok {
				n.Ver = int(v)
			}
			for _, f := range m.Fields {
				if f.Name == "id" || f.Name == "orbId" || f.Name == "version" {
					continue
				}
				v, ok := row[f.Name]
				if !ok || v == nil {
					continue
				}
				if !objectField(f) {
					n.Values[f.Name] = v
					continue
				}
				switch l := v.(type) {
				case map[string]any:
					if id, ok := l["orbId"].(string); ok {
						n.Links[f.Name] = []any{id}
					}
				case []any:
					for _, e := range l {
						if em, ok := e.(map[string]any); ok {
							if id, ok := em["orbId"].(string); ok {
								n.Links[f.Name] = append(n.Links[f.Name], id)
							}
						}
					}
				}
			}
			out = append(out, n)
		}
	}
	return out, nil
}

// enumValues reads every enum's members from the deployed schema.
// namespaceNameRe is the convention for a new namespace's name: an RFC 1123
// label, as Kubernetes namespaces use. Existing namespaces are not held to it.
var namespaceNameRe = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)

// namespaceExists reports whether the namespace's Namespace node exists.
func namespaceExists(ctx context.Context, dgraphURL, ns string) (bool, error) {
	data, err := postGraphQL(ctx, dgraphURL, `query($n: String!) { getNamespace(name: $n) { name } }`, map[string]any{"n": ns})
	if err != nil {
		return false, fmt.Errorf("read namespace %s: %w", ns, err)
	}
	return data["getNamespace"] != nil, nil
}

func enumValues(ctx context.Context, dgraphURL string) (map[string]map[string]bool, error) {
	data, err := postGraphQL(ctx, dgraphURL, `{ __schema { types { name kind enumValues { name } } } }`, nil)
	if err != nil {
		return nil, fmt.Errorf("read enum values: %w", err)
	}
	out := map[string]map[string]bool{}
	sch, _ := data["__schema"].(map[string]any)
	types, _ := sch["types"].([]any)
	for _, t := range types {
		tm, _ := t.(map[string]any)
		if tm["kind"] != "ENUM" {
			continue
		}
		name, _ := tm["name"].(string)
		vals := map[string]bool{}
		evs, _ := tm["enumValues"].([]any)
		for _, ev := range evs {
			if em, ok := ev.(map[string]any); ok {
				if s, ok := em["name"].(string); ok {
					vals[s] = true
				}
			}
		}
		out[name] = vals
	}
	return out, nil
}

func postGraphQL(ctx context.Context, url, query string, vars map[string]any) (map[string]any, error) {
	body, err := json.Marshal(map[string]any{"query": query, "variables": vars})
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	var out struct {
		Data   map[string]any `json:"data"`
		Errors []struct {
			Message string `json:"message"`
		} `json:"errors"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, fmt.Errorf("decode GraphQL response (HTTP %d): %w", resp.StatusCode, err)
	}
	if len(out.Errors) > 0 {
		return nil, errors.New(out.Errors[0].Message)
	}
	return out.Data, nil
}
