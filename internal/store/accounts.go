package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"time"
)

// ErrNotFound 表示按条件未查到记录。
var ErrNotFound = errors.New("store: not found")

// Account 是号池里的一个上游账号。凭据以加密形态存库，这里的 Credential 字段在读出后由上层解密填充（见 DAO 方法）。
type Account struct {
	ID    int64
	Email string // 来自上游，没给时为空
	Name  string
	// Identity 是账号在上游的身份（唯一，防重复导入）；Credential 是明文凭据（已解密，格式由上游适配定），
	// CredentialHint 是界面和日志里的称呼（打过码）。
	Identity       string
	Credential     string
	CredentialHint string
	// Plan 是套餐的显示名，Tier 是套餐 ID（见 upstream.PlanLister），不知道时为空。
	Plan           string
	Tier           string
	PlanExpiresAt  int64  // 订阅的到期时间（Unix 毫秒，付费套餐当前周期的结束），不知道时为 0
	Status         string // enabled | disabled
	DisabledReason string
	// MaxConcurrency 是单独设置的并发上限，0 表示跟随全局默认值。
	MaxConcurrency int
	ModelsJSON     string // 模型目录（JSON，见 upstream.MarshalModels）
	// ModelsRefreshedAt 是模型目录上次刷新的 Unix 毫秒。
	ModelsRefreshedAt int64
	// ModelsTag 是模型目录的版本标记（上游给的，如 ETag），不知道时为空。
	ModelsTag string
	// QuotaJSON 是额度窗口（JSON，见 upstream.MarshalQuota），还没查过时为空串；QuotaRefreshedAt 是上次查询的 Unix 毫秒。
	QuotaJSON        string
	QuotaRefreshedAt int64
	// ResetCredits 是可用的额度重置卡张数（随额度刷新），还没查到或上游没有重置卡时为 nil。
	ResetCredits *int
	// AutoResetCredits 是账号单独的自动使用重置卡设置，nil 表示跟随全局。
	AutoResetCredits *bool
	// CreditsJSON 是账号的付费点数（JSON，见 upstream.MarshalCredits），还没查到或上游没报点数时为空串；UseCredits 是
	// 点数续用的开关（套餐额度用完后扣点数接着用），默认关。
	CreditsJSON string
	UseCredits  bool
	// QuotaSettings 是按额度窗口名的设置（见 QuotaSetting），没设时为空表。
	QuotaSettings map[string]QuotaSetting
	// UpstreamSettings 是上游私有设置（JSON，由上游适配解释，比如客户端画像选择），空串表示跟随全局默认。
	// 通用层只透传、不解析；令牌刷新、快照刷新都不动它。
	UpstreamSettings string
	SyncedAt         int64 // 上次导入或手动同步的 Unix 毫秒
	// ProxyID 是绑定的代理，0 表示直连；ProxyURL 是它的地址（明文，已解密），ProxyDisabled 是它是否停用，
	// ProxyTimezone 是它的时区（手动指定的，没有时用测出的出口时区，都没有时为空），
	// 读账号时一起带出。
	ProxyID       int64
	ProxyURL      string
	ProxyDisabled bool
	ProxyTimezone string
	// GroupID 是所在的分组（见 AccountGroup），0 表示未分组。
	GroupID int64
	// Tags 是账号的标签（见 tags.go），按添加先后排，没有时为空切片。
	Tags      []string
	CreatedAt int64
	UpdatedAt int64
}

// Enabled 报告账号是否处于可调度状态。
func (a *Account) Enabled() bool { return a.Status == StatusEnabled }

func nowMs() int64 { return time.Now().UnixMilli() }

// CreateAccount 插入一个账号；identity（同一个上游账号）冲突时返回 ErrConflict。SyncedAt 不为 0 表示带着导入时取的
// 快照，同步时间和快照的刷新时间都记成建账号的时间：快照在建账号之前取，按调用方的时间记会早于加入时间几毫秒，额度预测
// 会当成本周期还没有读数。
func (s *Store) CreateAccount(ctx context.Context, enc Encryptor, a *Account) error {
	credEnc, err := enc.Encrypt(a.Credential)
	if err != nil {
		return err
	}
	now := nowMs()
	a.CreatedAt, a.UpdatedAt = now, now
	if a.Status == "" {
		a.Status = StatusEnabled
	}
	if a.ModelsJSON == "" {
		a.ModelsJSON = "[]"
	}
	if a.SyncedAt != 0 {
		a.SyncedAt = now
	}
	a.ModelsRefreshedAt = a.SyncedAt
	if a.QuotaJSON != "" {
		a.QuotaRefreshedAt = a.SyncedAt
	}
	res, err := s.execCtx(ctx, `
		INSERT INTO accounts
		  (identity,credential_enc,credential_hint,email,name,plan,tier,plan_expires_at,status,disabled_reason,models_json,
		   models_refreshed_at,models_tag,quota_json,quota_refreshed_at,reset_credits,credits_json,synced_at,proxy_id,created_at,updated_at)
		VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)
		ON CONFLICT(identity) DO NOTHING`,
		a.Identity, credEnc, a.CredentialHint, a.Email, a.Name, a.Plan, a.Tier, a.PlanExpiresAt, a.Status, a.DisabledReason, a.ModelsJSON,
		a.ModelsRefreshedAt, a.ModelsTag, a.QuotaJSON, a.QuotaRefreshedAt, a.ResetCredits, a.CreditsJSON, a.SyncedAt, nullID(a.ProxyID), a.CreatedAt, a.UpdatedAt)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrConflict
	}
	id, err := res.LastInsertId()
	if err != nil {
		return err
	}
	a.ID = id
	return nil
}

// ErrConflict 表示唯一约束冲突（如同一个账号已导入）。
var ErrConflict = errors.New("store: conflict")

func scanAccount(enc Encryptor, row interface{ Scan(...any) error }) (*Account, error) {
	var a Account
	var credEnc, proxyEnc, tags, quotaSettings string
	if err := row.Scan(&a.ID, &a.Identity, &credEnc, &a.CredentialHint, &a.Email, &a.Name, &a.Plan, &a.Tier, &a.PlanExpiresAt, &a.Status,
		&a.DisabledReason, &a.MaxConcurrency, &a.ModelsJSON, &a.ModelsRefreshedAt, &a.ModelsTag, &a.QuotaJSON, &a.QuotaRefreshedAt,
		&a.ResetCredits, &a.AutoResetCredits, &a.CreditsJSON, &a.UseCredits, &quotaSettings, &a.UpstreamSettings, &a.SyncedAt, &a.CreatedAt, &a.UpdatedAt, &a.ProxyID, &proxyEnc, &a.ProxyDisabled, &a.ProxyTimezone, &a.GroupID, &tags); err != nil {
		return nil, err
	}
	a.Tags = []string{}
	if err := json.Unmarshal([]byte(tags), &a.Tags); err != nil {
		return nil, err
	}
	if a.QuotaSettings = unmarshalQuotaSettings(quotaSettings); a.QuotaSettings == nil {
		a.QuotaSettings = map[string]QuotaSetting{}
	}
	var err error
	if proxyEnc != "" {
		if a.ProxyURL, err = enc.Decrypt(proxyEnc); err != nil {
			return nil, err
		}
	}
	if a.Credential, err = enc.Decrypt(credEnc); err != nil {
		return nil, err
	}
	return &a, nil
}

const accountCols = `id,identity,credential_enc,credential_hint,email,name,plan,tier,plan_expires_at,status,disabled_reason,max_concurrency,
	models_json,models_refreshed_at,models_tag,quota_json,quota_refreshed_at,reset_credits,auto_reset_credits,credits_json,use_credits,quota_settings,upstream_settings,synced_at,created_at,updated_at,COALESCE(proxy_id,0),
	COALESCE((SELECT p.url_enc FROM proxies p WHERE p.id = accounts.proxy_id),''),
	COALESCE((SELECT p.status = 'disabled' FROM proxies p WHERE p.id = accounts.proxy_id),0),
	COALESCE((SELECT CASE WHEN p.timezone != '' THEN p.timezone ELSE p.egress_timezone END FROM proxies p WHERE p.id = accounts.proxy_id),''),
	COALESCE(group_id,0),
	(SELECT json_group_array(tag) FROM (SELECT tag FROM account_tags t WHERE t.account_id = accounts.id ORDER BY t.rowid))`

// GetAccount 按 ID 读取账号。
func (s *Store) GetAccount(ctx context.Context, enc Encryptor, id int64) (*Account, error) {
	row := s.reader.QueryRowContext(ctx, `SELECT `+accountCols+` FROM accounts WHERE id=?`, id)
	a, err := scanAccount(enc, row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	return a, err
}

// GetAccountByIdentity 按上游身份读取账号，没有时返回 ErrNotFound。
func (s *Store) GetAccountByIdentity(ctx context.Context, enc Encryptor, identity string) (*Account, error) {
	row := s.reader.QueryRowContext(ctx, `SELECT `+accountCols+` FROM accounts WHERE identity=?`, identity)
	a, err := scanAccount(enc, row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	return a, err
}

// ListAccounts 返回全部账号，按创建时间升序。
func (s *Store) ListAccounts(ctx context.Context, enc Encryptor) ([]*Account, error) {
	rows, err := s.reader.QueryContext(ctx, `SELECT `+accountCols+` FROM accounts ORDER BY created_at`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*Account
	for rows.Next() {
		a, err := scanAccount(enc, rows)
		if err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// ListEnabledAccounts 返回可调度账号，用于选号。
func (s *Store) ListEnabledAccounts(ctx context.Context, enc Encryptor) ([]*Account, error) {
	rows, err := s.reader.QueryContext(ctx,
		`SELECT `+accountCols+` FROM accounts WHERE status='enabled' ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*Account
	for rows.Next() {
		a, err := scanAccount(enc, rows)
		if err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// UpdateAccountCredential 换掉账号的凭据和称呼（重新导入同一个账号时用）。
func (s *Store) UpdateAccountCredential(ctx context.Context, enc Encryptor, id int64, credential, hint string) error {
	credEnc, err := enc.Encrypt(credential)
	if err != nil {
		return err
	}
	_, err = s.execCtx(ctx, `UPDATE accounts SET credential_enc=?,credential_hint=?,updated_at=? WHERE id=?`,
		credEnc, hint, nowMs(), id)
	return err
}

// SetAccountCredential 换掉账号的凭据，称呼不变（令牌刷新后凭据轮换时用）。
func (s *Store) SetAccountCredential(ctx context.Context, enc Encryptor, id int64, credential string) error {
	credEnc, err := enc.Encrypt(credential)
	if err != nil {
		return err
	}
	_, err = s.execCtx(ctx, `UPDATE accounts SET credential_enc=?,updated_at=? WHERE id=?`, credEnc, nowMs(), id)
	return err
}

// AccountSnapshot 是一次刷新拿到的上游快照（见 UpdateAccountSnapshot）。空串的字段这次没取到，不改；ModelsTag 是
// 目录的版本标记，随 ModelsJSON 一起写（目录没有标记时写成空串）。Natives 是目录里模型的原样对象（键是内容标识），
// 不随快照写，先用 SaveModelNatives 存。
type AccountSnapshot struct {
	Email, Plan, Tier string
	// PlanExpiresAt 是订阅的到期时间（Unix 毫秒），0 表示这次没拿到，不改库里的。
	PlanExpiresAt int64
	ModelsJSON    string
	ModelsTag     string
	QuotaJSON     string
	// ResetCredits 是可用的额度重置卡张数，nil 表示这次没拿到，不改库里的。
	ResetCredits *int
	// CreditsJSON 是付费点数（见 upstream.MarshalCredits），空串表示这次没拿到，不改库里的。
	CreditsJSON string
	Natives     map[string]string
}

// UpdateAccountSnapshot 回写一次刷新拿到的快照，更新对应部分的刷新时间；synced 为真（导入、手动同步）时同时记同步时间。
// 账号不存在时返回 ErrNotFound。
func (s *Store) UpdateAccountSnapshot(ctx context.Context, id int64, snap AccountSnapshot, synced bool) error {
	now := nowMs()
	res, err := s.execCtx(ctx, `
		UPDATE accounts SET
		  email = COALESCE(NULLIF(?1,''), email),
		  plan = COALESCE(NULLIF(?2,''), plan),
		  tier = COALESCE(NULLIF(?3,''), tier),
		  plan_expires_at = CASE WHEN ?10 > 0 THEN ?10 ELSE plan_expires_at END,
		  models_json = COALESCE(NULLIF(?4,''), models_json),
		  models_refreshed_at = CASE WHEN ?4 <> '' THEN ?6 ELSE models_refreshed_at END,
		  models_tag = CASE WHEN ?4 <> '' THEN ?9 ELSE models_tag END,
		  quota_json = COALESCE(NULLIF(?5,''), quota_json),
		  quota_refreshed_at = CASE WHEN ?5 <> '' THEN ?6 ELSE quota_refreshed_at END,
		  reset_credits = COALESCE(?11, reset_credits),
		  credits_json = COALESCE(NULLIF(?12,''), credits_json),
		  synced_at = CASE WHEN ?7 THEN ?6 ELSE synced_at END,
		  updated_at = ?6
		WHERE id = ?8`,
		snap.Email, snap.Plan, snap.Tier, snap.ModelsJSON, snap.QuotaJSON, now, synced, id, snap.ModelsTag, snap.PlanExpiresAt,
		snap.ResetCredits, snap.CreditsJSON)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// SetAccountResetCredits 记下账号可用的额度重置卡张数（列出卡时上游给的）。账号不存在时返回 ErrNotFound。
func (s *Store) SetAccountResetCredits(ctx context.Context, id int64, n int) error {
	res, err := s.execCtx(ctx, `UPDATE accounts SET reset_credits=?,updated_at=? WHERE id=?`, n, nowMs(), id)
	if err != nil {
		return err
	}
	if rows, _ := res.RowsAffected(); rows == 0 {
		return ErrNotFound
	}
	return nil
}

// SetAccountUseCredits 设置账号的点数续用开关。账号不存在时返回 ErrNotFound。
func (s *Store) SetAccountUseCredits(ctx context.Context, id int64, on bool) error {
	res, err := s.execCtx(ctx, `UPDATE accounts SET use_credits=?,updated_at=? WHERE id=?`, on, nowMs(), id)
	if err != nil {
		return err
	}
	if rows, _ := res.RowsAffected(); rows == 0 {
		return ErrNotFound
	}
	return nil
}

// SetAccountAutoResetCredits 设置账号单独的自动使用重置卡设置，nil 表示跟随全局。
func (s *Store) SetAccountAutoResetCredits(ctx context.Context, id int64, on *bool) error {
	res, err := s.execCtx(ctx, `UPDATE accounts SET auto_reset_credits=?,updated_at=? WHERE id=?`, on, nowMs(), id)
	if err != nil {
		return err
	}
	if rows, _ := res.RowsAffected(); rows == 0 {
		return ErrNotFound
	}
	return nil
}

// SetAccountMaxConcurrency 设置账号单独的并发上限，0 表示跟随全局默认值。
func (s *Store) SetAccountMaxConcurrency(ctx context.Context, id int64, n int) error {
	res, err := s.execCtx(ctx, `UPDATE accounts SET max_concurrency=?,updated_at=? WHERE id=?`, n, nowMs(), id)
	if err != nil {
		return err
	}
	if rows, _ := res.RowsAffected(); rows == 0 {
		return ErrNotFound
	}
	return nil
}

// SetAccountUpstreamSettings 设置账号的上游私有设置（JSON，由上游适配解释），空串表示跟随全局默认。
func (s *Store) SetAccountUpstreamSettings(ctx context.Context, id int64, settings string) error {
	res, err := s.execCtx(ctx, `UPDATE accounts SET upstream_settings=?,updated_at=? WHERE id=?`, settings, nowMs(), id)
	if err != nil {
		return err
	}
	if rows, _ := res.RowsAffected(); rows == 0 {
		return ErrNotFound
	}
	return nil
}

// SetAccountStatus 启用/停用账号，并记录停用原因。
func (s *Store) SetAccountStatus(ctx context.Context, id int64, status, reason string) error {
	_, err := s.execCtx(ctx,
		`UPDATE accounts SET status=?,disabled_reason=?,updated_at=? WHERE id=?`,
		status, reason, nowMs(), id)
	return err
}

// DisableAccount 停用账号并记下原因，返回是否真的改了：账号已经因同一原因停用时不改，返回 false
// （如再检测被封禁的账号又收到封禁），调用方据此不重复告警。账号不存在也返回 false。
func (s *Store) DisableAccount(ctx context.Context, id int64, reason string) (bool, error) {
	res, err := s.execCtx(ctx,
		`UPDATE accounts SET status=?,disabled_reason=?,updated_at=? WHERE id=? AND NOT (status=? AND disabled_reason=?)`,
		StatusDisabled, reason, nowMs(), id, StatusDisabled, reason)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

// idList 返回 IN 子句的占位符和参数。
func idList(ids []int64) (string, []any) {
	args := make([]any, len(ids))
	for i, id := range ids {
		args[i] = id
	}
	return strings.TrimSuffix(strings.Repeat("?,", len(ids)), ","), args
}

// SetAccountsStatus 批量启用或停用账号（一条语句），清空停用原因，返回实际改动的行数。
func (s *Store) SetAccountsStatus(ctx context.Context, ids []int64, status string) (int64, error) {
	if len(ids) == 0 {
		return 0, nil
	}
	in, args := idList(ids)
	res, err := s.execCtx(ctx, `UPDATE accounts SET status=?,disabled_reason='',updated_at=? WHERE id IN (`+in+`)`,
		append([]any{status, nowMs()}, args...)...)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// DeleteAccounts 批量删除账号（一条语句），返回实际删除的行数。冷却记录随外键级联删除。
func (s *Store) DeleteAccounts(ctx context.Context, ids []int64) (int64, error) {
	if len(ids) == 0 {
		return 0, nil
	}
	in, args := idList(ids)
	res, err := s.execCtx(ctx, `DELETE FROM accounts WHERE id IN (`+in+`)`, args...)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// DeleteAccount 删除账号。
func (s *Store) DeleteAccount(ctx context.Context, id int64) error {
	_, err := s.execCtx(ctx, `DELETE FROM accounts WHERE id=?`, id)
	return err
}
