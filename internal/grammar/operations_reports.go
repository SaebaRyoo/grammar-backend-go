package grammar

import (
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/gin-gonic/gin"
)

const reportZone = "Asia/Shanghai"
const listSize = 20

type reportPeriod struct {
	Days  int       `json:"days"`
	Start time.Time `json:"start"`
	End   time.Time `json:"end"`
}

func reportDates(c *gin.Context) (reportPeriod, bool) {
	days, err := strconv.Atoi(c.DefaultQuery("days", "7"))
	if err != nil || (days != 7 && days != 14 && days != 30) {
		WriteError(c.Writer, &APIError{Status: 400, Message: "统计范围支持 7、14 或 30 天。"})
		return reportPeriod{}, false
	}
	zone, err := time.LoadLocation(reportZone)
	if err != nil {
		WriteError(c.Writer, err)
		return reportPeriod{}, false
	}
	now := time.Now().In(zone)
	today := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, zone)
	return reportPeriod{Days: days, Start: today.AddDate(0, 0, 1-days), End: now}, true
}

type rowReader interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}

func readRows[T any](ctx context.Context, db rowReader, query string, args []any, scan func(*sql.Rows, *T) error) ([]T, error) {
	rows, err := db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items := []T{}
	for rows.Next() {
		var item T
		if err := scan(rows, &item); err != nil {
			return nil, err
		}
		items = append(items, item)
	}
	return items, rows.Err()
}

type reportTotals struct {
	Active    int `json:"active"`
	Views     int `json:"views"`
	Starts    int `json:"starts"`
	Completed int `json:"completed"`
}

func periodTotals(ctx context.Context, tx *sql.Tx, start, end time.Time) (reportTotals, error) {
	var totals reportTotals
	// The completion rate uses sessions started in this period, observed at its cutoff.
	err := tx.QueryRowContext(ctx, `
		SELECT count(DISTINCT owner_key),
		       count(*) FILTER (WHERE event_type='page_view'),
		       count(*) FILTER (WHERE event_type='training_start'),
		       (SELECT count(*) FROM training_sessions
		        WHERE created_at >= $1 AND created_at < $2 AND completed_at < $2)
		FROM operations_events WHERE occurred_at >= $1 AND occurred_at < $2`, start, end).
		Scan(&totals.Active, &totals.Views, &totals.Starts, &totals.Completed)
	return totals, err
}

type trendDay struct {
	Day    string `json:"day"`
	Active int    `json:"active"`
	Views  int    `json:"views"`
	Starts int    `json:"starts"`
}
type eventCount struct {
	Type  string `json:"type"`
	Count int    `json:"count"`
}
type courseReport struct {
	ID       int    `json:"id"`
	Title    string `json:"title"`
	TitleEN  string `json:"titleEn"`
	Level    string `json:"level"`
	Featured bool   `json:"featured"`
	Answers  int    `json:"answers"`
	Learners int    `json:"learners"`
	Views    int    `json:"views"`
	Clicks   int    `json:"clicks"`
}

func courseReports(ctx context.Context, db rowReader, p reportPeriod, ranking bool) ([]courseReport, error) {
	query := `
		WITH activity AS (
		    SELECT coalesce((source.content->>'mergedInto')::integer,e.rule_id) AS rule_id,
		           count(*) FILTER (WHERE e.event_type IN ('training_answer','lesson_check')) AS answers,
		           count(DISTINCT e.owner_key) FILTER (WHERE e.event_type IN ('training_answer','lesson_check')) AS learners,
		           count(*) FILTER (WHERE e.event_type='page_view') AS views,
		           count(*) FILTER (WHERE e.event_type='featured_click') AS clicks
		    FROM operations_events e LEFT JOIN grammar_rules source ON source.id=e.rule_id
		    WHERE e.rule_id IS NOT NULL AND e.occurred_at >= $1 AND e.occurred_at < $2
		    GROUP BY 1
		)
		SELECT r.id,coalesce(nullif(r.content->>'titleZh',''),r.title),r.title,r.level,
		       EXISTS(SELECT 1 FROM featured_rules f JOIN grammar_rules source ON source.id=f.rule_id
		              WHERE coalesce((source.content->>'mergedInto')::integer,source.id)=r.id),
		       coalesce(a.answers,0),coalesce(a.learners,0),coalesce(a.views,0),coalesce(a.clicks,0)
		FROM grammar_rules r LEFT JOIN activity a ON a.rule_id=r.id
		WHERE coalesce((r.content->>'mergedInto')::integer,0)=0`
	if ranking {
		query += " AND a.answers > 0 ORDER BY a.answers DESC, a.learners DESC, r.id LIMIT 5"
	} else {
		query += " ORDER BY r.level,r.id"
	}
	return readRows(ctx, db, query, []any{p.Start, p.End}, func(r *sql.Rows, item *courseReport) error {
		return r.Scan(&item.ID, &item.Title, &item.TitleEN, &item.Level, &item.Featured, &item.Answers, &item.Learners, &item.Views, &item.Clicks)
	})
}

func (s *Server) operationsOverview(c *gin.Context) {
	p, ok := reportDates(c)
	if !ok {
		return
	}
	ctx := c.Request.Context()
	tx, err := s.Store.DB.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	if err != nil {
		WriteError(c.Writer, err)
		return
	}
	defer tx.Rollback()
	current, err := periodTotals(ctx, tx, p.Start, p.End)
	if err != nil {
		WriteError(c.Writer, err)
		return
	}
	previous, err := periodTotals(ctx, tx, p.Start.AddDate(0, 0, -p.Days), p.End.AddDate(0, 0, -p.Days))
	if err != nil {
		WriteError(c.Writer, err)
		return
	}
	trend, err := readRows(ctx, tx, `
		WITH activity AS (
		    SELECT (occurred_at AT TIME ZONE 'Asia/Shanghai')::date AS day,
		           count(DISTINCT owner_key) AS active,
		           count(*) FILTER (WHERE event_type='page_view') AS views,
		           count(*) FILTER (WHERE event_type='training_start') AS starts
		    FROM operations_events WHERE occurred_at >= $1 AND occurred_at < $2 GROUP BY 1
		), days AS (
		    SELECT ($1::timestamptz AT TIME ZONE 'Asia/Shanghai')::date + i AS day
		    FROM generate_series(0,$3::integer-1) AS i
		)
		SELECT to_char(d.day,'YYYY-MM-DD'),coalesce(a.active,0),coalesce(a.views,0),coalesce(a.starts,0)
		FROM days d LEFT JOIN activity a USING(day) ORDER BY d.day`, []any{p.Start, p.End, p.Days},
		func(r *sql.Rows, d *trendDay) error { return r.Scan(&d.Day, &d.Active, &d.Views, &d.Starts) })
	if err != nil {
		WriteError(c.Writer, err)
		return
	}
	counts, err := readRows(ctx, tx, `SELECT event_type,count(*) FROM operations_events
		WHERE occurred_at >= $1 AND occurred_at < $2 GROUP BY event_type ORDER BY event_type`, []any{p.Start, p.End},
		func(r *sql.Rows, e *eventCount) error { return r.Scan(&e.Type, &e.Count) })
	if err != nil {
		WriteError(c.Writer, err)
		return
	}
	top, err := courseReports(ctx, tx, p, true)
	if err != nil {
		WriteError(c.Writer, err)
		return
	}
	if err = tx.Commit(); err != nil {
		WriteError(c.Writer, err)
		return
	}
	WriteJSON(c.Writer, 200, gin.H{"period": p, "current": current, "previous": previous, "trend": trend, "counts": counts, "topCourses": top})
}

func (s *Server) operationsCourses(c *gin.Context) {
	p, ok := reportDates(c)
	if !ok {
		return
	}
	items, err := courseReports(c.Request.Context(), s.Store.DB, p, false)
	if err != nil {
		WriteError(c.Writer, err)
		return
	}
	WriteJSON(c.Writer, 200, gin.H{"items": items})
}

var operationTypes = map[string]bool{"page_view": true, "featured_click": true, "sign_up": true, "training_start": true, "training_answer": true, "training_complete": true, "lesson_check": true}

type eventPosition struct {
	At   time.Time `json:"at"`
	Type string    `json:"type"`
	ID   string    `json:"id"`
}
type eventReport struct {
	eventPosition
	Guest  bool   `json:"guest"`
	Detail string `json:"detail"`
	Course string `json:"course"`
}

func (s *Server) operationsEventList(c *gin.Context) {
	p, ok := reportDates(c)
	if !ok {
		return
	}
	kind := c.Query("type")
	if kind != "" && !operationTypes[kind] {
		WriteError(c.Writer, &APIError{Status: 400, Message: "未知的事件类型。"})
		return
	}
	args := []any{p.Start, p.End, kind}
	query := `SELECT e.occurred_at,e.event_type,e.event_id,e.owner_key NOT LIKE 'user:%',e.detail,
		       coalesce(nullif(r.content->>'titleZh',''),r.title,'')
		FROM operations_events e LEFT JOIN grammar_rules r ON r.id=e.rule_id
		WHERE e.occurred_at >= $1 AND e.occurred_at < $2 AND ($3='' OR e.event_type=$3)`
	if cursor := c.Query("cursor"); cursor != "" {
		var after eventPosition
		raw, err := base64.RawURLEncoding.DecodeString(cursor)
		if len(cursor) > 512 || err != nil || json.Unmarshal(raw, &after) != nil || after.At.IsZero() || !operationTypes[after.Type] || !validID(after.ID) {
			WriteError(c.Writer, &APIError{Status: 400, Message: "分页位置无效，请刷新。"})
			return
		}
		query += " AND (e.occurred_at,e.event_type,e.event_id) < ($4,$5,$6)"
		args = append(args, after.At, after.Type, after.ID)
	}
	query += " ORDER BY e.occurred_at DESC,e.event_type DESC,e.event_id DESC LIMIT " + strconv.Itoa(listSize+1)
	items, err := readRows(c.Request.Context(), s.Store.DB, query, args, func(r *sql.Rows, e *eventReport) error {
		return r.Scan(&e.At, &e.Type, &e.ID, &e.Guest, &e.Detail, &e.Course)
	})
	if err != nil {
		WriteError(c.Writer, err)
		return
	}
	next := ""
	if len(items) > listSize {
		items = items[:listSize]
		raw, _ := json.Marshal(items[listSize-1].eventPosition)
		next = base64.RawURLEncoding.EncodeToString(raw)
	}
	WriteJSON(c.Writer, 200, gin.H{"items": items, "nextCursor": next})
}

type learnerReport struct {
	User
	Followup bool      `json:"followup"`
	Created  time.Time `json:"createdAt"`
	LastSeen time.Time `json:"lastSeen"`
	Starts   int       `json:"starts"`
	Answers  int       `json:"answers"`
}

func (s *Server) operationsLearners(c *gin.Context) {
	page, err := strconv.Atoi(c.DefaultQuery("page", "1"))
	search := strings.TrimSpace(c.Query("q"))
	followup := c.Query("followup")
	if err != nil || page < 1 || page > 100000 || utf8.RuneCountInString(search) > 100 || (followup != "" && followup != "true") {
		WriteError(c.Writer, &APIError{Status: 400, Message: "无效的搜索或页码。"})
		return
	}
	query := `WITH learners AS (
		SELECT id,name,email,created_at,needs_followup FROM app_users
		WHERE ($1='' OR strpos(lower(name),lower($1))>0 OR strpos(lower(email),lower($1))>0)
		  AND (NOT $4::boolean OR needs_followup)
		ORDER BY created_at DESC,id LIMIT $2 OFFSET $3
	)
	SELECT u.id,u.name,u.email,u.created_at,coalesce(a.last_seen,u.created_at),a.starts,a.answers,u.needs_followup
	FROM learners u CROSS JOIN LATERAL (
		SELECT max(occurred_at) AS last_seen,count(*) FILTER (WHERE event_type='training_start') AS starts,
		       count(*) FILTER (WHERE event_type IN ('training_answer','lesson_check')) AS answers
		FROM operations_events WHERE owner_key='user:' || u.id::text
	) a ORDER BY u.created_at DESC,u.id`
	items, err := readRows(c.Request.Context(), s.Store.DB, query, []any{search, listSize + 1, (page - 1) * listSize, followup == "true"},
		func(r *sql.Rows, u *learnerReport) error {
			return r.Scan(&u.ID, &u.Name, &u.Email, &u.Created, &u.LastSeen, &u.Starts, &u.Answers, &u.Followup)
		})
	if err != nil {
		WriteError(c.Writer, err)
		return
	}
	more := len(items) > listSize
	if more {
		items = items[:listSize]
	}
	WriteJSON(c.Writer, 200, gin.H{"items": items, "hasMore": more})
}
