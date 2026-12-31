package credential

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/elleryq/playcue/internal/audit"
	"github.com/elleryq/playcue/internal/core"
	"github.com/elleryq/playcue/internal/core/identity"
	"github.com/elleryq/playcue/internal/query"
	"github.com/elleryq/playcue/internal/secret"
	"github.com/elleryq/playcue/internal/store"
	"github.com/elleryq/playcue/internal/store/db"
)

const maxName = 512

// Credential 是一個 credential。OrganizationID 為 nil 時是個人的，權限只來自角色指派。
type Credential struct {
	ID               int64  `db:"id"`
	Name             string `db:"name"`
	Description      string `db:"description"`
	OrganizationID   *int64 `db:"organization_id"`
	CredentialTypeID int64  `db:"credential_type_id"`
	// Inputs 是資料庫中的內容，機密欄位是密文。以 Display 輸出，以 Service.Resolve 取得明文。
	Inputs       json.RawMessage `db:"inputs"`
	Created      time.Time       `db:"created"`
	Modified     time.Time       `db:"modified"`
	CreatedByID  *int64          `db:"created_by_id"`
	ModifiedByID *int64          `db:"modified_by_id"`
}

const (
	columns = "{t}.id, {t}.name, {t}.description, {t}.organization_id, {t}.credential_type_id, {t}.inputs, " +
		"{t}.created, {t}.modified, {t}.created_by_id, {t}.modified_by_id"
	typeColumns = "{t}.id, {t}.namespace, {t}.kind, {t}.name, {t}.description, {t}.managed, {t}.created, {t}.modified"
)

// fieldInputs 是 inputs 在稽核紀錄中的欄位名稱。整個 inputs 視為敏感，只記錄有修改。
const fieldInputs = "inputs"

var credentialAudit = audit.Define(audit.TypeCredential, []audit.Field[Credential]{
	{Name: "name", Get: func(c Credential) any { return c.Name }},
	{Name: "description", Get: func(c Credential) any { return c.Description }},
	{Name: "organization", Get: func(c Credential) any { return c.OrganizationID }},
	{Name: "credential_type", Get: func(c Credential) any { return c.CredentialTypeID }},
}, fieldInputs)

func init() { identity.OnDeleteOrganization(deleteOfOrganization) }

// Changes 是要修改的欄位，nil 表示不修改。
type Changes struct {
	Name, Description *string
	// Organization 不是 nil 時把組織改為 *Organization；它是 nil 時改為個人的 credential。
	Organization **int64
	TypeID       *int64
	// Inputs 取代全部的輸入；機密欄位的值是 secret.Placeholder 時保留原本的值。
	Inputs Inputs
}

// Apply 回傳套用變更後的 c，不含 Inputs。
func (ch Changes) Apply(c Credential) Credential {
	if ch.Name != nil {
		c.Name = *ch.Name
	}
	if ch.Description != nil {
		c.Description = *ch.Description
	}
	if ch.Organization != nil {
		c.OrganizationID = *ch.Organization
	}
	if ch.TypeID != nil {
		c.CredentialTypeID = *ch.TypeID
	}
	return c
}

// Service 存取 credential 與 credential type，可以同時在多個 goroutine 中使用。寫入的方法的 actor 與稽核
// 紀錄同 identity.Service。
type Service struct {
	conn store.Conn
	keys *secret.Keyring
}

// New 建立 Service。conn 可以是連線池或交易；keys 為 nil 時不能讀寫機密欄位。
func New(conn store.Conn, keys *secret.Keyring) *Service { return &Service{conn: conn, keys: keys} }

// WithTx 回傳在交易 tx 中執行的 Service。
func (s *Service) WithTx(tx pgx.Tx) *Service { return &Service{conn: tx, keys: s.keys} }

// List 回傳符合查詢（以 Schema 組成）的一頁 credential。
func (s *Service) List(ctx context.Context, q *query.Query, limit, offset int) ([]Credential, error) {
	return store.List[Credential](ctx, s.conn, q, columns, limit, offset)
}

// Count 回傳符合查詢的 credential 數。
func (s *Service) Count(ctx context.Context, q *query.Query) (int64, error) {
	return store.Count(ctx, s.conn, q)
}

// ListTypes 回傳符合查詢（以 TypeSchema 組成）的一頁 credential type。
func (s *Service) ListTypes(ctx context.Context, q *query.Query, limit, offset int) ([]Type, error) {
	return store.List[Type](ctx, s.conn, q, typeColumns, limit, offset)
}

// CountTypes 回傳符合查詢的 credential type 數。
func (s *Service) CountTypes(ctx context.Context, q *query.Query) (int64, error) {
	return store.Count(ctx, s.conn, q)
}

// GetType 以 id 查詢 credential type；不存在時回傳 core.ErrNotFound。
func (s *Service) GetType(ctx context.Context, id int64) (Type, error) {
	q := query.New(TypeSchema)
	q.And(TypeSchema.Eq("id", id))
	return one(s.ListTypes(ctx, q, 1, 0))
}

func one[T any](items []T, err error) (T, error) {
	if err == nil && len(items) == 0 {
		err = core.ErrNotFound
	}
	if err != nil {
		return *new(T), err
	}
	return items[0], nil
}

// Display 回傳給 API 輸出的 inputs：機密欄位有值時是 secret.Placeholder。t 是 c 的類型。
func (c Credential) Display(t Type) (map[string]any, error) {
	v, err := c.decode()
	if err != nil {
		return nil, err
	}
	d := t.Inputs()
	for name, x := range v {
		f := d.field(name)
		s, _ := x.(string)
		if f != nil && f.Secret && !f.stored(x) || f == nil && secret.IsCiphertext(s) {
			v[name] = secret.Placeholder
		}
	}
	return v, nil
}

func (c Credential) decode() (map[string]any, error) {
	v := map[string]any{}
	if err := json.Unmarshal(c.Inputs, &v); err != nil {
		return nil, fmt.Errorf("credential %d: invalid inputs", c.ID)
	}
	return v, nil
}

func ref(id int64, field string) secret.Ref {
	return secret.Ref{Type: "credential", ID: strconv.FormatInt(id, 10), Field: field}
}

// open 解密 c 的 inputs，有任何值無法解密時失敗。
func (s *Service) open(c Credential, d Definition) (Inputs, error) {
	v, broken, err := s.openAll(c, d)
	if err != nil {
		return nil, err
	}
	for _, name := range slices.Sorted(maps.Keys(broken)) {
		return nil, fmt.Errorf("credential %d: %s: %w", c.ID, name, broken[name])
	}
	return v, nil
}

// openAll 解密 c 的 inputs；無法解密的欄位（例如金鑰遺失）不在 v 中，而是在 broken。
func (s *Service) openAll(c Credential, d Definition) (v Inputs, broken map[string]error, err error) {
	if v, err = c.decode(); err != nil {
		return nil, nil, err
	}
	broken = map[string]error{}
	for name, x := range v {
		f := d.field(name)
		if f == nil || !f.Secret || f.stored(x) {
			continue
		}
		ciphertext, _ := x.(string)
		plaintext, err := s.keys.Decrypt(ref(c.ID, name), ciphertext)
		if err != nil {
			broken[name] = err
			delete(v, name)
			continue
		}
		v[name] = string(plaintext)
	}
	return v, broken, nil
}

// seal 加密 in 的機密欄位，回傳要存放的 JSON。
func (s *Service) seal(ctx context.Context, tx pgx.Tx, id int64, d Definition, in Inputs) (json.RawMessage, error) {
	out := make(map[string]any, len(in))
	for name, x := range in {
		if f := d.field(name); f.Secret && !f.stored(x) {
			ciphertext, err := s.keys.Encrypt(ctx, tx, ref(id, name), []byte(x.(string)))
			if err != nil {
				return nil, err
			}
			x = ciphertext
		}
		out[name] = x
	}
	return json.Marshal(out)
}

// Create 建立 c 描述的 credential；c 的 ID、Inputs 與時間欄位會被忽略。owner 是個人的 credential 的擁有者，
// 寫入稽核紀錄（組織的為 0）。權限的檢查與擁有者的角色指派由呼叫端在同一個交易中處理。
//
// inputs 不合格時回傳 *InputError，其他欄位不合格時回傳 *core.ValidationError。
func (s *Service) Create(ctx context.Context, actor *int64, c Credential, in Inputs, owner int64) (Credential, error) {
	if err := validateFields(c); err != nil {
		return Credential{}, err
	}
	var out Credential
	err := pgx.BeginFunc(ctx, s.conn, func(tx pgx.Tx) error {
		t, err := s.WithTx(tx).writeType(ctx, c.CredentialTypeID)
		if err != nil {
			return err
		}
		if in, err = merge(t.Inputs(), in, nil); err != nil {
			return err
		}
		if err := validate(t.Inputs(), in); err != nil {
			return err
		}
		q := db.New(tx)
		id, err := q.NextCredentialID(ctx)
		if err != nil {
			return err
		}
		stored, err := s.seal(ctx, tx, id, t.Inputs(), in)
		if err != nil {
			return err
		}
		row, err := q.CreateCredential(ctx, db.CreateCredentialParams{
			ID: id, Name: c.Name, Description: c.Description, OrganizationID: c.OrganizationID,
			CredentialTypeID: c.CredentialTypeID, Inputs: stored, ActorID: actor,
		})
		if err != nil {
			return constraintError(err, c)
		}
		out = Credential(row)
		var secrets []string
		if len(in) > 0 {
			secrets = append(secrets, fieldInputs)
		}
		return record(ctx, tx, actor, audit.Create, out, credentialAudit.Values(out, secrets...), owner, out.OrganizationID)
	})
	return out, err
}

// Lock 在交易 tx 中鎖住 credential 並回傳最新的內容，給之後以 Update 套用 ch 使用。
// 不存在時回傳 core.ErrNotFound，ch 指定的組織不存在時回傳 organization 的欄位錯誤。
//
// 鎖的順序是金鑰的登記（與 secret.Rotate 相同）、組織、credential（與刪除組織相同）。
func (s *Service) Lock(ctx context.Context, tx pgx.Tx, id int64, ch Changes) (Credential, error) {
	if ch.Inputs != nil || ch.TypeID != nil {
		if err := s.keys.Hold(ctx, tx); err != nil {
			return Credential{}, err
		}
	}
	if ch.Organization != nil && *ch.Organization != nil {
		_, err := db.New(tx).KeyShareOrganization(ctx, **ch.Organization)
		if errors.Is(err, pgx.ErrNoRows) {
			return Credential{}, invalidPK("organization", **ch.Organization)
		}
		if err != nil {
			return Credential{}, err
		}
	}
	row, err := db.New(tx).LockCredential(ctx, id)
	if errors.Is(err, pgx.ErrNoRows) {
		err = core.ErrNotFound
	}
	return Credential(row), err
}

// Update 對 cur 套用 ch。cur 必須是在交易 tx 中以相同的 ch 呼叫 Lock 的結果。錯誤同 Create。
//
// 只修改類型時，原本的 inputs 要符合新的類型。
func (s *Service) Update(ctx context.Context, tx pgx.Tx, actor *int64, cur Credential, ch Changes) (Credential, error) {
	next := ch.Apply(cur)
	if err := validateFields(next); err != nil {
		return Credential{}, err
	}
	stored, inputsChanged := cur.Inputs, false
	if ch.Inputs != nil || next.CredentialTypeID != cur.CredentialTypeID {
		var err error
		if stored, inputsChanged, err = s.updateInputs(ctx, tx, cur, next.CredentialTypeID, ch.Inputs); err != nil {
			return Credential{}, err
		}
	}
	var secrets []string
	if inputsChanged {
		secrets = append(secrets, fieldInputs)
	}
	q := db.New(tx)
	row, err := q.UpdateCredential(ctx, db.UpdateCredentialParams{
		ID: cur.ID, Name: next.Name, Description: next.Description, OrganizationID: next.OrganizationID,
		CredentialTypeID: next.CredentialTypeID, Inputs: stored, ActorID: actor,
	})
	if err != nil {
		return Credential{}, constraintError(err, next)
	}
	out := Credential(row)
	changes := credentialAudit.Diff(cur, out, secrets...)
	if len(changes) == 0 {
		return out, nil
	}
	owner, err := ownerOf(ctx, tx, cur)
	if err != nil {
		return Credential{}, err
	}
	return out, record(ctx, tx, actor, audit.Update, out, changes, owner, cur.OrganizationID, out.OrganizationID)
}

// updateInputs 回傳 cur 改為類型 typeID、輸入改為 in（nil 表示不變）之後要存放的內容，以及輸入是否改變。
func (s *Service) updateInputs(ctx context.Context, tx pgx.Tx, cur Credential, typeID int64, in Inputs) (json.RawMessage, bool, error) {
	svc := s.WithTx(tx)
	oldType, err := svc.GetType(ctx, cur.CredentialTypeID)
	if err != nil {
		return nil, false, err
	}
	t, err := svc.writeType(ctx, typeID)
	if err != nil {
		return nil, false, err
	}
	old, broken, err := s.openAll(cur, oldType.Inputs())
	if err != nil {
		return nil, false, err
	}
	// 金鑰遺失之後仍要能重新輸入（ADR 0043），只有要保留的值必須能解密。
	unreadable := map[string][]string{}
	for name := range broken {
		if in == nil || in[name] == secret.Placeholder {
			unreadable[name] = []string{"The stored value cannot be decrypted. Enter a new value."}
		}
	}
	if len(unreadable) > 0 {
		return nil, false, &InputError{Fields: unreadable}
	}
	if in == nil {
		in = old
	}
	if in, err = merge(t.Inputs(), in, old); err != nil {
		return nil, false, err
	}
	if err := validate(t.Inputs(), in); err != nil {
		return nil, false, err
	}
	if oldType.NamespaceName() == NamespaceVault && t.NamespaceName() == NamespaceVault {
		// 沒有設定過、沒有送出都與空字串相同，所以省略也不能移除。
		before, _ := old["vault_id"].(string)
		if after, _ := in["vault_id"].(string); after != before {
			return nil, false, &InputError{Message: "Vault IDs cannot be changed once they have been created."}
		}
	}
	if typeID == cur.CredentialTypeID && len(broken) == 0 && reflect.DeepEqual(old, in) {
		return cur.Inputs, false, nil
	}
	stored, err := s.seal(ctx, tx, cur.ID, t.Inputs(), in)
	return stored, true, err
}

// Hold 在交易 tx 中鎖住金鑰的登記，給之後要在同一個交易中 Create、但會先鎖住其他資料列的呼叫端使用
// （順序見 Lock）。
func (s *Service) Hold(ctx context.Context, tx pgx.Tx) error { return s.keys.Hold(ctx, tx) }

// Delete 刪除 c。c 必須是在交易 tx 中呼叫 Lock 的結果。
func (s *Service) Delete(ctx context.Context, tx pgx.Tx, actor *int64, c Credential) error {
	return remove(ctx, tx, actor, c)
}

func remove(ctx context.Context, tx pgx.Tx, actor *int64, c Credential) error {
	owner, err := ownerOf(ctx, tx, c) // 角色指派隨著 credential 刪除，要先讀取
	if err != nil {
		return err
	}
	q := db.New(tx)
	jobs, err := q.ListActiveCredentialJobs(ctx, c.ID)
	if err != nil {
		return err
	}
	if len(jobs) > 0 {
		return core.JobsActive(audit.TypeJob, jobs)
	}
	if _, err := q.DeleteCredential(ctx, c.ID); err != nil {
		return err
	}
	return record(ctx, tx, actor, audit.Delete, c, credentialAudit.Values(c), owner, c.OrganizationID)
}

// deleteOfOrganization 刪除組織下的 credential 並記錄，見 identity.OnDeleteOrganization。
func deleteOfOrganization(ctx context.Context, tx pgx.Tx, actor *int64, orgID int64) error {
	rows, err := db.New(tx).LockOrganizationCredentials(ctx, &orgID)
	if err != nil {
		return err
	}
	for _, row := range rows {
		if err := remove(ctx, tx, actor, Credential(row)); err != nil {
			return err
		}
	}
	return nil
}

// ownerOf 回傳個人的 credential 的擁有者，給稽核紀錄使用；組織的、或沒有擁有者時為 0。
func ownerOf(ctx context.Context, tx pgx.Tx, c Credential) (int64, error) {
	if c.OrganizationID != nil {
		return 0, nil
	}
	return db.New(tx).FirstCredentialAdmin(ctx, &c.ID)
}

// record 記錄 credential 的變更。orgs 是所屬的組織；移到其他組織時是新舊兩個。
func record(ctx context.Context, tx pgx.Tx, actor *int64, op audit.Operation, c Credential, changes audit.Changes, owner int64, orgs ...*int64) error {
	e := audit.Entry{
		Operation: op, Object: audit.Object{Type: audit.TypeCredential, ID: c.ID, Name: c.Name},
		Subject: owner, Changes: changes,
	}
	for i, o := range orgs {
		if o != nil && (i == 0 || orgs[0] == nil || *orgs[0] != *o) {
			e.Organizations = append(e.Organizations, *o)
		}
	}
	return audit.Record(ctx, tx, actor, e)
}

// writeType 查詢要寫入的類型；不存在時是 credential_type 的欄位錯誤。
func (s *Service) writeType(ctx context.Context, id int64) (Type, error) {
	t, err := s.GetType(ctx, id)
	if errors.Is(err, core.ErrNotFound) {
		return t, invalidPK("credential_type", id)
	}
	return t, err
}

// Reencrypt 在 secret.Rotate 的交易中以第一把金鑰重新加密所有 credential，回傳修改的 credential 數量。有任何值
// 無法處理時回傳列出全部的錯誤（不包含值），呼叫端要 rollback。
func (s *Service) Reencrypt(ctx context.Context, tx pgx.Tx) (int, error) {
	q := db.New(tx)
	rows, err := q.LockCredentialInputs(ctx)
	if err != nil {
		return 0, fmt.Errorf("list credentials: %w", err)
	}
	n := 0
	var errs []error
	for _, row := range rows {
		c := Credential{ID: row.ID, Inputs: row.Inputs}
		v, err := c.decode()
		if err != nil {
			errs = append(errs, err)
			continue
		}
		d, changed := definition(row.Namespace), false
		for name, x := range v {
			f := d.field(name)
			stored, _ := x.(string)
			// 不認得的欄位（其他版本寫入的）是密文時也要重新加密。
			if f == nil && !secret.IsCiphertext(stored) || f != nil && (!f.Secret || f.stored(x)) {
				continue
			}
			out, updated, err := s.keys.Reencrypt(ref(row.ID, name), stored)
			if err != nil {
				errs = append(errs, fmt.Errorf("credential %d: %s: %w", row.ID, name, err))
				continue
			}
			v[name], changed = out, changed || updated
		}
		if !changed {
			continue
		}
		b, err := json.Marshal(v)
		if err != nil {
			return 0, err
		}
		if err := q.ReplaceCredentialInputs(ctx, db.ReplaceCredentialInputsParams{ID: row.ID, Inputs: b}); err != nil {
			return 0, fmt.Errorf("credential %d: %w", row.ID, err)
		}
		n++
	}
	return n, errors.Join(errs...)
}

func validateFields(c Credential) error {
	ve := &core.ValidationError{}
	for _, f := range []struct{ name, value string }{{"name", c.Name}, {"description", c.Description}} {
		switch {
		case strings.ContainsRune(f.value, 0):
			ve.AddField(f.name, "Null characters are not allowed.")
		case f.name == "name" && f.value == "":
			ve.AddField(f.name, "This field may not be blank.")
		case f.name == "name" && utf8.RuneCountInString(f.value) > maxName:
			ve.AddField(f.name, fmt.Sprintf("Ensure this field has no more than %d characters.", maxName))
		}
	}
	return ve.Err()
}

// constraintError 把唯一性與外鍵的違反轉成驗證錯誤，訊息同 Django。
func constraintError(err error, c Credential) error {
	pgErr, ok := errors.AsType[*pgconn.PgError](err)
	switch {
	case !ok:
	case pgErr.Code == "23503" && core.IsActorConstraint(pgErr.ConstraintName):
		return fmt.Errorf("%w (%s)", core.ErrUnknownActor, pgErr.ConstraintName)
	case pgErr.ConstraintName == "credentials_organization_id_name_credential_type_id_key":
		return core.NonFieldError("Credential with this Organization, Name and Credential type already exists.")
	case pgErr.ConstraintName == "credentials_organization_id_fkey" && c.OrganizationID != nil:
		return invalidPK("organization", *c.OrganizationID)
	}
	return err
}

func invalidPK(field string, id int64) error {
	return core.FieldError(field, fmt.Sprintf(`Invalid pk "%d" - object does not exist.`, id))
}
