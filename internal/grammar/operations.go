package grammar

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"

	"github.com/gin-gonic/gin"
)

func (s *Server) mountOperations(router *gin.Engine) {
	api := router.Group("/api/v1")
	api.POST("/analytics/events", wrapHTTP(s.collectWebEvent))
	api.GET("/featured-rules", s.featuredRules)
	api.POST("/admin/auth", func(c *gin.Context) { s.Auth.changeSession(c.Writer, c.Request, adminSession) })
	admin := api.Group("/admin", s.requireAdmin)
	admin.GET("/me", func(c *gin.Context) { WriteJSON(c.Writer, 200, c.MustGet("operator")) })
	admin.GET("/overview", s.operationsOverview)
	admin.GET("/events", s.operationsEventList)
	admin.GET("/learners", s.operationsLearners)
	admin.POST("/learners/:id/followup", s.setLearnerFollowup)
	admin.GET("/courses", s.operationsCourses)
	admin.POST("/courses/:id/featured", s.setFeatured)
	admin.GET("/billing/overview", s.billingOverview)
	admin.GET("/billing/prices", s.billingPrices)
	admin.POST("/billing/prices", s.publishBillingPrice)
	admin.GET("/billing/ledger", s.adminBillingLedger)
	admin.GET("/billing/usage", s.adminBillingUsage)
}

func (s *Server) requireAdmin(c *gin.Context) {
	deny := func(err error) { WriteError(c.Writer, err); c.Abort() }
	user, err := s.Auth.currentUser(c.Request, adminSession)
	if err != nil {
		deny(err)
		return
	}
	if user == nil {
		deny(&APIError{Status: 401, Message: "请登录管理员账号。"})
		return
	}
	if !user.IsAdmin {
		deny(&APIError{Status: 403, Message: "当前账号没有管理权限。"})
		return
	}
	c.Set("operator", *user)
	c.Next()
}

// SetAdminAccess is called by the server CLI. Public registration only creates learners.
func (s *Store) SetAdminAccess(ctx context.Context, email string, grant bool) error {
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var id string
	err = tx.QueryRowContext(ctx, "SELECT id FROM app_users WHERE email=$1 FOR UPDATE", strings.ToLower(strings.TrimSpace(email))).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("请先在学习端注册该账号")
	}
	if err != nil {
		return err
	}
	if grant {
		_, err = tx.ExecContext(ctx, "INSERT INTO admin_members(user_id) VALUES($1) ON CONFLICT DO NOTHING", id)
	} else {
		_, err = tx.ExecContext(ctx, "DELETE FROM admin_members WHERE user_id=$1", id)
	}
	if err != nil {
		return err
	}
	return tx.Commit()
}

var webPages = map[string]bool{
	"home": true, "rules": true, "lesson": true, "topics": true, "topic": true,
	"materials": true, "material": true, "training_setup": true, "training": true,
	"progress": true, "login": true, "register": true, "document": true,
	"billing": true,
}

func (s *Server) collectWebEvent(w http.ResponseWriter, r *http.Request) {
	var in struct {
		ID       string `json:"id"`
		Type     string `json:"type"`
		Page     string `json:"page"`
		RuleSlug string `json:"ruleSlug"`
	}
	if err := DecodeJSON(w, r, &in); err != nil {
		WriteError(w, err)
		return
	}
	click := in.Type == "featured_click"
	if !validID(in.ID) || !webPages[in.Page] || (!click && in.Type != "page_view") ||
		(click && (in.Page != "home" && in.Page != "rules" || in.RuleSlug == "")) ||
		(in.RuleSlug != "" && !click && in.Page != "lesson") {
		WriteError(w, &APIError{Status: 400, Message: "无效的页面事件。"})
		return
	}
	var ruleID *int
	if in.RuleSlug != "" {
		for _, rule := range s.Content.Rules {
			if rule.Slug == in.RuleSlug {
				ruleID = &rule.ID
				break
			}
		}
		if ruleID == nil {
			WriteError(w, &APIError{Status: 400, Message: "课程不存在。"})
			return
		}
	}
	identity, err := s.Auth.Identity(w, r)
	if err != nil {
		WriteError(w, err)
		return
	}
	ctx := r.Context()
	tx, err := s.Store.DB.BeginTx(ctx, nil)
	if err != nil {
		WriteError(w, err)
		return
	}
	defer tx.Rollback()
	// Serialize this visitor's short intake transaction so parallel writes respect the limit.
	if _, err = tx.ExecContext(ctx, "SELECT pg_advisory_xact_lock(hashtextextended($1, 17))", identity.Owner); err != nil {
		WriteError(w, err)
		return
	}
	var limited bool
	err = tx.QueryRowContext(ctx, `SELECT EXISTS(
		SELECT 1 FROM analytics_web_events WHERE owner_key=$1 AND occurred_at>now()-interval '1 minute' OFFSET 119)
		AND NOT EXISTS(SELECT 1 FROM analytics_web_events WHERE event_id=$2)`, identity.Owner, in.ID).Scan(&limited)
	if err != nil {
		WriteError(w, err)
		return
	}
	if limited {
		w.Header().Set("Retry-After", "60")
		WriteError(w, &APIError{Status: 429, Message: "页面事件过于频繁。"})
		return
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO analytics_web_events(event_id,event_type,owner_key,page,rule_id)
		VALUES ($1,$2,$3,$4,$5) ON CONFLICT (event_id) DO NOTHING`, in.ID, in.Type, identity.Owner, in.Page, ruleID)
	if err == nil {
		err = tx.Commit()
	}
	if err != nil {
		WriteError(w, err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) featuredRules(c *gin.Context) {
	rows, err := s.Store.DB.QueryContext(c.Request.Context(), "SELECT rule_id FROM featured_rules ORDER BY featured_at DESC,rule_id")
	if err != nil {
		WriteError(c.Writer, err)
		return
	}
	defer rows.Close()
	ids := []int{}
	seen := map[int]bool{}
	for rows.Next() {
		var id int
		if err = rows.Scan(&id); err != nil {
			WriteError(c.Writer, err)
			return
		}
		id = s.Content.canonicalRuleID(id)
		if !seen[id] {
			ids = append(ids, id)
			seen[id] = true
		}
	}
	if err = rows.Err(); err != nil {
		WriteError(c.Writer, err)
		return
	}
	WriteJSON(c.Writer, 200, gin.H{"ruleIds": ids})
}

func (s *Server) setLearnerFollowup(c *gin.Context) {
	id := c.Param("id")
	var input struct {
		Followup *bool `json:"followup"`
	}
	if err := DecodeJSON(c.Writer, c.Request, &input); err != nil {
		WriteError(c.Writer, err)
		return
	}
	if !validID(id) || input.Followup == nil {
		WriteError(c.Writer, &APIError{Status: 400, Message: "请选择有效的学员和跟进状态。"})
		return
	}
	var saved bool
	err := s.Store.DB.QueryRowContext(c.Request.Context(),
		"UPDATE app_users SET needs_followup=$1 WHERE id=$2 RETURNING needs_followup", *input.Followup, id).Scan(&saved)
	if errors.Is(err, sql.ErrNoRows) {
		err = &APIError{Status: 404, Message: "学员不存在。"}
	}
	if err != nil {
		WriteError(c.Writer, err)
		return
	}
	WriteJSON(c.Writer, 200, gin.H{"id": id, "followup": saved})
}

func (s *Server) setFeatured(c *gin.Context) {
	id, err := strconv.Atoi(c.Param("id"))
	if err != nil || id < 1 {
		WriteError(c.Writer, &APIError{Status: 400, Message: "无效的课程编号。"})
		return
	}
	var in struct {
		Featured *bool `json:"featured"`
	}
	if err = DecodeJSON(c.Writer, c.Request, &in); err != nil {
		WriteError(c.Writer, err)
		return
	}
	if in.Featured == nil {
		WriteError(c.Writer, &APIError{Status: 400, Message: "请选择推荐状态。"})
		return
	}
	id = s.Content.canonicalRuleID(id)
	ctx := c.Request.Context()
	tx, err := s.Store.DB.BeginTx(ctx, nil)
	if err != nil {
		WriteError(c.Writer, err)
		return
	}
	defer tx.Rollback()
	var exists int
	err = tx.QueryRowContext(ctx, "SELECT id FROM grammar_rules WHERE id=$1 FOR UPDATE", id).Scan(&exists)
	if errors.Is(err, sql.ErrNoRows) {
		WriteError(c.Writer, &APIError{Status: 404, Message: "课程不存在。"})
		return
	}
	if err == nil {
		_, err = tx.ExecContext(ctx, `DELETE FROM featured_rules WHERE rule_id IN
		    (SELECT id FROM grammar_rules WHERE (content->>'mergedInto')::integer=$1)`, id)
	}
	if err == nil {
		if *in.Featured {
			_, err = tx.ExecContext(ctx, "INSERT INTO featured_rules(rule_id,featured_by) VALUES($1,$2) ON CONFLICT DO NOTHING", id, c.MustGet("operator").(User).ID)
		} else {
			_, err = tx.ExecContext(ctx, "DELETE FROM featured_rules WHERE rule_id=$1", id)
		}
	}
	if err == nil {
		err = tx.Commit()
	}
	if err != nil {
		WriteError(c.Writer, err)
		return
	}
	WriteJSON(c.Writer, 200, gin.H{"id": id, "featured": *in.Featured})
}
