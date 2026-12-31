package jobtemplate

import (
	"slices"

	"github.com/elleryq/playcue/internal/core/identity"
	"github.com/elleryq/playcue/internal/core/inventory"
	"github.com/elleryq/playcue/internal/core/project"
	"github.com/elleryq/playcue/internal/query"
)

const (
	jobsOf   = "FROM jobs jr JOIN unified_jobs jj ON jj.id = jr.id WHERE jr.job_template_id = {t}.id AND jj.status "
	active   = jobsOf + "IN ('new', 'pending', 'waiting', 'running') ORDER BY jr.id DESC LIMIT 1"
	finished = jobsOf + "IN ('successful', 'failed', 'error', 'canceled') ORDER BY jj.finished DESC, jr.id DESC LIMIT 1"

	currentJob = "(SELECT jr.id " + active + ")"
	lastJob    = "(SELECT jr.id " + finished + ")"
)

// NeverUpdated 是沒有 job 的 job template 的狀態，值同 AWX。
const NeverUpdated = project.NeverUpdated

// Schema 是 job template 可以篩選、排序與搜尋的欄位。狀態由 job 計算。
var Schema = &query.Schema{
	Model: "JobTemplate", Type: "job_template", Table: "job_templates {t}",
	Fields: slices.Concat(refFields(), optionFields(), askFields(), []query.Field{
		identity.OrganizationRef("organization", "organization_id"),
		project.Ref("project", "project_id"),
		inventory.Ref("inventory", "inventory_id"),
		{Name: "execution_environment", Column: "{t}.execution_environment_id", Type: query.Int},
		{Name: "last_job_run", Column: "(SELECT jj.finished " + finished + ")", Type: query.Time},
		{Name: "last_job_failed", Column: "coalesce((SELECT jj.failed " + finished + "), false)", Type: query.Bool},
		{Name: "status", Type: query.String, Column: "coalesce((SELECT jj.status " + active + "), (SELECT jj.status " + finished +
			"), '" + NeverUpdated + "')"},
		{Name: "created", Column: "{t}.created", Type: query.Time},
		{Name: "modified", Column: "{t}.modified", Type: query.Time},
		identity.UserRef("created_by", "created_by_id"),
		identity.UserRef("modified_by", "modified_by_id"),
	}),
	Search: []string{"name", "description"},
	Order:  []string{"name"},
}

func refFields() []query.Field {
	return []query.Field{
		{Name: "id", Column: "{t}.id", Type: query.Int},
		{Name: "name", Column: "{t}.name", Type: query.String},
		{Name: "description", Column: "{t}.description", Type: query.String},
	}
}

var refSchema = &query.Schema{Model: "JobTemplate", Type: "job_template", Table: "job_templates {t}", Fields: refFields()}

// Ref 回傳指向 job template 的關聯欄位，只能以 id、name、description 篩選與排序（ADR 0037），column 是外鍵欄位。
func Ref(name, column string) query.Field {
	return query.Field{
		Name: name, Column: "{t}." + column, Type: query.Ref,
		Relation: &query.Relation{Schema: refSchema, From: "job_templates {r}", Where: "{r}.id = {t}." + column},
	}
}

// JobSchema 是 job 可以篩選、排序與搜尋的欄位。{t} 是 jobs，{t}j 是 unified_jobs。
var JobSchema = &query.Schema{
	Model: "Job", Type: "job", Table: "jobs {t} JOIN unified_jobs {t}j ON {t}j.id = {t}.id",
	Fields: slices.Concat([]query.Field{
		{Name: "id", Column: "{t}.id", Type: query.Int},
		{Name: "name", Column: "{t}j.name", Type: query.String},
		{Name: "description", Column: "{t}j.description", Type: query.String},
		Ref("job_template", "job_template_id"),
		Ref("unified_job_template", "job_template_id"),
		{Name: "launch_type", Column: "{t}j.launch_type", Type: query.String},
		{Name: "status", Column: "{t}j.status", Type: query.String},
		{Name: "failed", Column: "{t}j.failed", Type: query.Bool},
		{Name: "started", Column: "{t}j.started", Type: query.Time},
		{Name: "finished", Column: "{t}j.finished", Type: query.Time},
		{Name: "canceled_on", Column: "{t}j.canceled_on", Type: query.Time},
		{Name: "job_explanation", Column: "{t}j.job_explanation", Type: query.String},
		{Name: "execution_node", Column: "{t}j.execution_node", Type: query.String},
		{Name: "execution_environment", Column: "coalesce({t}j.execution_environment_id, {t}.requested_environment_id)", Type: query.Int},
		{Name: "work_unit_id", Column: "{t}j.work_unit_id", Type: query.String},
		project.Ref("project", "project_id"),
		inventory.Ref("inventory", "inventory_id"),
		{Name: "scm_revision", Column: "{t}.scm_revision", Type: query.String},
		{Name: "created", Column: "{t}j.created", Type: query.Time},
		{Name: "modified", Column: "{t}j.modified", Type: query.Time},
		jobRef(identity.OrganizationRef("organization", "organization_id"), "organization_id"),
		jobRef(identity.UserRef("created_by", "created_by_id"), "created_by_id"),
	}, optionFields()),
	Search: []string{"name", "description"},
	Order:  []string{"id"},
}

// TemplateCredentials 是 job template 的 credential，加在 credential.Schema 的查詢上。
func TemplateCredentials(id int64) query.Cond {
	return query.SQL(func(arg func(any) string, t string) string {
		return t + ".id IN (SELECT tc.credential_id FROM job_template_credentials tc WHERE tc.job_template_id = " + arg(id) + ")"
	})
}

// JobCredentials 是 job 使用的 credential，加在 credential.Schema 的查詢上。
func JobCredentials(id int64) query.Cond {
	return query.SQL(func(arg func(any) string, t string) string {
		return t + ".id IN (SELECT jc.credential_id FROM job_credentials jc WHERE jc.job_id = " + arg(id) + ")"
	})
}

// jobRef 把關聯 f 的外鍵改為 unified_jobs 的 column。
func jobRef(f query.Field, column string) query.Field {
	rel := *f.Relation
	f.Column, rel.Where = "{t}j."+column, "{r}.id = {t}j."+column
	f.Relation = &rel
	return f
}
