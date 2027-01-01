package project

import (
	"github.com/elleryq/playcue/internal/core/credential"
	"github.com/elleryq/playcue/internal/core/identity"
	"github.com/elleryq/playcue/internal/query"
)

// 只給一個 job 使用的 update（sync）不影響 project 的狀態（ADR 0053）。
const (
	updatesOf = "FROM project_updates pu JOIN unified_jobs pj ON pj.id = pu.id WHERE pu.project_id = {t}.id AND NOT pu.sync AND pj.status "
	active    = updatesOf + "IN ('new', 'pending', 'waiting', 'running') ORDER BY pu.id DESC LIMIT 1"
	finished  = updatesOf + "IN ('successful', 'failed', 'error', 'canceled') ORDER BY pj.finished DESC, pu.id DESC LIMIT 1"

	currentUpdate = "(SELECT pu.id " + active + ")"
	lastUpdate    = "(SELECT pu.id " + finished + ")"
)

// NeverUpdated 是沒有 update 的 project 的狀態。
const NeverUpdated = "never updated"

// Schema 是 project 可以篩選、排序與搜尋的欄位。狀態由 update 計算。
var Schema = &query.Schema{
	Model: "Project", Type: "project", Table: "projects {t}",
	Fields: append(refFields(),
		identity.OrganizationRef("organization", "organization_id"),
		query.Field{Name: "scm_type", Column: "{t}.scm_type", Type: query.String},
		query.Field{Name: "scm_url", Column: "{t}.scm_url", Type: query.String},
		query.Field{Name: "scm_branch", Column: "{t}.scm_branch", Type: query.String},
		query.Field{Name: "scm_refspec", Column: "{t}.scm_refspec", Type: query.String},
		query.Field{Name: "scm_clean", Column: "{t}.scm_clean", Type: query.Bool},
		query.Field{Name: "scm_delete_on_update", Column: "{t}.scm_delete_on_update", Type: query.Bool},
		credential.Ref("credential", "credential_id"),
		query.Field{Name: "timeout", Column: "{t}.timeout", Type: query.Int},
		query.Field{Name: "scm_revision", Column: "{t}.scm_revision", Type: query.String},
		query.Field{Name: "last_job_run", Column: "(SELECT pj.finished " + finished + ")", Type: query.Time},
		query.Field{Name: "last_job_failed", Column: "coalesce((SELECT pj.failed " + finished + "), false)", Type: query.Bool},
		query.Field{Name: "status", Type: query.String, Column: "coalesce((SELECT pj.status " + active + "), (SELECT pj.status " + finished +
			"), '" + NeverUpdated + "')"},
		query.Field{Name: "scm_update_on_launch", Column: "{t}.scm_update_on_launch", Type: query.Bool},
		query.Field{Name: "scm_update_cache_timeout", Column: "{t}.scm_update_cache_timeout", Type: query.Int},
		query.Field{Name: "allow_override", Column: "{t}.allow_override", Type: query.Bool},
		query.Field{Name: "default_environment", Column: "{t}.default_environment_id", Type: query.Int},
		query.Field{Name: "created", Column: "{t}.created", Type: query.Time},
		query.Field{Name: "modified", Column: "{t}.modified", Type: query.Time},
		identity.UserRef("created_by", "created_by_id"),
		identity.UserRef("modified_by", "modified_by_id"),
	),
	Search: []string{"name", "description"},
	Order:  []string{"id"},
}

func refFields() []query.Field {
	return []query.Field{
		{Name: "id", Column: "{t}.id", Type: query.Int},
		{Name: "name", Column: "{t}.name", Type: query.String},
		{Name: "description", Column: "{t}.description", Type: query.String},
	}
}

var refSchema = &query.Schema{Model: "Project", Type: "project", Table: "projects {t}", Fields: refFields()}

// Ref 回傳指向 project 的關聯欄位，只能以 id、name、description 篩選與排序（ADR 0037），column 是外鍵欄位。
func Ref(name, column string) query.Field {
	return query.Field{
		Name: name, Column: "{t}." + column, Type: query.Ref,
		Relation: &query.Relation{Schema: refSchema, From: "projects {r}", Where: "{r}.id = {t}." + column},
	}
}

// UpdateSchema 是 project update 可以篩選、排序與搜尋的欄位。{t} 是 project_updates，{t}j 是 unified_jobs。
var UpdateSchema = &query.Schema{
	Model: "ProjectUpdate", Type: "project_update", Table: "project_updates {t} JOIN unified_jobs {t}j ON {t}j.id = {t}.id",
	Fields: []query.Field{
		{Name: "id", Column: "{t}.id", Type: query.Int},
		{Name: "name", Column: "{t}j.name", Type: query.String},
		{Name: "description", Column: "{t}j.description", Type: query.String},
		Ref("project", "project_id"),
		Ref("unified_job_template", "project_id"),
		{Name: "launch_type", Column: "{t}j.launch_type", Type: query.String},
		{Name: "status", Column: "{t}j.status", Type: query.String},
		{Name: "failed", Column: "{t}j.failed", Type: query.Bool},
		{Name: "started", Column: "{t}j.started", Type: query.Time},
		{Name: "finished", Column: "{t}j.finished", Type: query.Time},
		{Name: "canceled_on", Column: "{t}j.canceled_on", Type: query.Time},
		{Name: "job_explanation", Column: "{t}j.job_explanation", Type: query.String},
		{Name: "execution_node", Column: "{t}j.execution_node", Type: query.String},
		{Name: "execution_environment", Column: "{t}j.execution_environment_id", Type: query.Int},
		{Name: "work_unit_id", Column: "{t}j.work_unit_id", Type: query.String},
		{Name: "scm_type", Column: "{t}.scm_type", Type: query.String},
		{Name: "scm_url", Column: "{t}.scm_url", Type: query.String},
		{Name: "scm_branch", Column: "{t}.scm_branch", Type: query.String},
		{Name: "scm_refspec", Column: "{t}.scm_refspec", Type: query.String},
		{Name: "scm_revision", Column: "{t}.scm_revision", Type: query.String},
		credential.Ref("credential", "credential_id"),
		{Name: "timeout", Column: "{t}.timeout", Type: query.Int},
		{Name: "created", Column: "{t}j.created", Type: query.Time},
		{Name: "modified", Column: "{t}j.modified", Type: query.Time},
		createdBy,
	},
	Search: []string{"name", "description"},
	Order:  []string{"id"},
}

// createdBy 是啟動者。UserRef 的欄位在 {t}，這裡在 {t}j。
var createdBy = func() query.Field {
	f := identity.UserRef("created_by", "created_by_id")
	rel := *f.Relation
	f.Column, rel.Where = "{t}j.created_by_id", "{r}.id = {t}j.created_by_id"
	f.Relation = &rel
	return f
}()
