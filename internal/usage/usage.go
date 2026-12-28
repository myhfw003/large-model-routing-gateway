// Package usage 把请求用量异步落 SQLite，便于长期对账（DESIGN §3.3 / §8）。
//
// 决策日志 JSONL 仍是主记录；SQLite 是可选副本，写入失败只记日志，
// 绝不阻塞或影响请求。未配置 telemetry.usage_db 时不打开数据库。
package usage

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"log"
	"net/url"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	_ "modernc.org/sqlite" // 纯 Go SQLite 驱动，注册为 "sqlite"

	"github.com/myhfw003/large-model-routing-gateway/internal/telemetry"
)

const (
	queueSize    = 4096
	batchSize    = 100
	flushEvery   = 250 * time.Millisecond
	pruneEvery   = 24 * time.Hour
	writeTimeout = 5 * time.Second
)

const schema = `
CREATE TABLE IF NOT EXISTS usage_records (
  request_id       TEXT PRIMARY KEY,
  ts               INTEGER NOT NULL,              -- Unix 毫秒
  client           TEXT NOT NULL DEFAULT '',
  agent            TEXT NOT NULL DEFAULT '',
  protocol         TEXT NOT NULL DEFAULT '',
  requested_model  TEXT NOT NULL DEFAULT '',
  model            TEXT NOT NULL DEFAULT '',
  provider         TEXT NOT NULL DEFAULT '',
  tier             TEXT NOT NULL DEFAULT '',
  mode             TEXT NOT NULL DEFAULT '',
  complexity       REAL NOT NULL DEFAULT 0,
  input_tokens     INTEGER NOT NULL DEFAULT 0,
  output_tokens    INTEGER NOT NULL DEFAULT 0,
  cache_read_tokens INTEGER NOT NULL DEFAULT 0,
  total_tokens     INTEGER NOT NULL DEFAULT 0,
  cost             REAL NOT NULL DEFAULT 0,
  list_cost        REAL NOT NULL DEFAULT 0,    -- 按挂牌价估算（含订阅模型）
  status           TEXT NOT NULL DEFAULT '',
  error            TEXT NOT NULL DEFAULT '',
  ttft_ms          INTEGER NOT NULL DEFAULT 0,
  duration_ms      INTEGER NOT NULL DEFAULT 0,
  attempts         INTEGER NOT NULL DEFAULT 1,
  usage_estimated  INTEGER NOT NULL DEFAULT 0,
  cache_hit        INTEGER NOT NULL DEFAULT 0,
  prefix_hash      TEXT NOT NULL DEFAULT '',
  prefix_state     TEXT NOT NULL DEFAULT '',
  prefix_break     TEXT NOT NULL DEFAULT '',
  shadow_model     TEXT NOT NULL DEFAULT '',
  absorbed         TEXT NOT NULL DEFAULT '',
  switched_from    TEXT NOT NULL DEFAULT '',   -- 换模型前的模型（provider/model）
  sticky_hit       INTEGER NOT NULL DEFAULT 0, -- 本轮沿用了会话上一轮的模型
  session          TEXT NOT NULL DEFAULT '',   -- 会话键短哈希（不含消息正文）
  kind             TEXT NOT NULL DEFAULT '',   -- 旁路/辅助调用类型（classifier 等），普通请求为空
  unpriced         INTEGER NOT NULL DEFAULT 0  -- 模型没有配置价格（费用未知）
);
CREATE INDEX IF NOT EXISTS idx_usage_ts ON usage_records(ts);
CREATE INDEX IF NOT EXISTS idx_usage_client_ts ON usage_records(client, ts);
CREATE INDEX IF NOT EXISTS idx_usage_model_ts ON usage_records(model, ts);
`

// Store 是 SQLite 用量库。Record 非阻塞，后台批量写入。
type Store struct {
	db        *sql.DB
	roDB      *sql.DB // 独立只读连接，避免汇总查询与后台写入争抢单写连接
	ch        chan telemetry.DecisionRecord
	done      chan struct{}
	wg        sync.WaitGroup
	retention time.Duration

	enqueued atomic.Int64
	written  atomic.Int64
	dropped  atomic.Int64

	// lastDropWarn 是上一次「队列满丢弃」告警的 UnixNano，用于限流打印。
	lastDropWarn atomic.Int64
}

// Open 打开（必要时创建）用量库，建表并启动后台写入。
//
// retention > 0 时启动时清理一次，之后每 24 小时按该时长清理旧记录；
// retention 为 0 表示永久保留。
func Open(path string, retention time.Duration) (*Store, error) {
	if path == "" {
		return nil, fmt.Errorf("用量库路径为空")
	}
	if dir := filepath.Dir(path); dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return nil, fmt.Errorf("创建用量库目录: %w", err)
		}
	}
	db, err := sql.Open("sqlite", path)
	if err != nil {
		return nil, fmt.Errorf("打开用量库: %w", err)
	}
	// SQLite 只允许一个写者；单连接避免 SQLITE_BUSY。
	db.SetMaxOpenConns(1)
	if _, err := db.Exec(`PRAGMA journal_mode=WAL; PRAGMA busy_timeout=5000; PRAGMA synchronous=NORMAL;`); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("初始化用量库: %w", err)
	}
	if _, err := db.Exec(schema); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("创建用量表: %w", err)
	}
	if err := migrateSchema(db); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("迁移用量表: %w", err)
	}

	roDB, err := openReadOnly(path)
	if err != nil {
		// 只读连接失败只影响汇总查询；写入与请求链路不受影响。
		log.Printf("用量库只读连接不可用，汇总查询将不可用: %v", err)
	}

	s := &Store{
		db:        db,
		roDB:      roDB,
		ch:        make(chan telemetry.DecisionRecord, queueSize),
		done:      make(chan struct{}),
		retention: retention,
	}
	// 启动时先清一次过期记录：否则每次重启都要再等 24 小时才轮到第一次清理，
	// 过期数据在保留期外还能被查询、还占着磁盘。
	if retention > 0 {
		s.prune(time.Now())
	}
	s.wg.Add(1)
	go s.loop()
	return s, nil
}

// migrateSchema 为已有的用量库补齐新增的列。
//
// CREATE TABLE IF NOT EXISTS 不会给已存在的表加列：老库直接跑新语句会因为
// 列不存在而写入失败，用量明细会整批丢弃。补列只做加法，不动已有数据。
func migrateSchema(db *sql.DB) error {
	rows, err := db.Query(`PRAGMA table_info(usage_records)`)
	if err != nil {
		return err
	}
	have := map[string]bool{}
	for rows.Next() {
		var cid, notnull, pk int
		var name, typ string
		var dflt any
		if err := rows.Scan(&cid, &name, &typ, &notnull, &dflt, &pk); err != nil {
			rows.Close()
			return err
		}
		have[name] = true
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	rows.Close()

	for _, col := range []struct{ name, ddl string }{
		{"switched_from", "TEXT NOT NULL DEFAULT ''"},
		{"sticky_hit", "INTEGER NOT NULL DEFAULT 0"},
		{"list_cost", "REAL NOT NULL DEFAULT 0"},
		{"session", "TEXT NOT NULL DEFAULT ''"},
		{"kind", "TEXT NOT NULL DEFAULT ''"},
		{"unpriced", "INTEGER NOT NULL DEFAULT 0"},
	} {
		if have[col.name] {
			continue
		}
		if _, err := db.Exec(`ALTER TABLE usage_records ADD COLUMN ` + col.name + ` ` + col.ddl); err != nil {
			return fmt.Errorf("补齐列 %s: %w", col.name, err)
		}
	}
	// 依赖新增列的索引必须等列补齐后再建：老库上在 schema 里建会因为列还不存在而失败。
	if _, err := db.Exec(`CREATE INDEX IF NOT EXISTS idx_usage_session_ts ON usage_records(session, ts)`); err != nil {
		return fmt.Errorf("创建会话索引: %w", err)
	}
	return nil
}

// openReadOnly 打开同一 SQLite 文件的只读连接。WAL 模式下读写可以并发，
// 避免 TUI/CLI 的聚合查询阻塞后台批量写入。
func openReadOnly(path string) (*sql.DB, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return nil, fmt.Errorf("解析用量库绝对路径: %w", err)
	}
	u := url.URL{Scheme: "file", Path: abs}
	db, err := sql.Open("sqlite", u.String()+"?mode=ro")
	if err != nil {
		return nil, err
	}
	// 单连接保证 busy_timeout 对所有查询生效；汇总查询量很小，串行足够。
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, err := db.ExecContext(ctx, `PRAGMA busy_timeout=5000`); err != nil {
		_ = db.Close()
		return nil, err
	}
	return db, nil
}

// Record 把一条决策记录排入写队列。队列满时丢弃并计数，不阻塞请求。
func (s *Store) Record(rec telemetry.DecisionRecord) {
	if s == nil {
		return
	}
	s.enqueued.Add(1)
	select {
	case s.ch <- rec:
	default:
		total := s.dropped.Add(1)
		s.written.Add(1) // 视为已处理，避免 WaitIdle 一直被阻塞
		// 队列满意味着用量明细开始丢数据，这是需要人知道的事：不打印的话，
		// 看板和报表只是数字变小，没人会发现少了记录。限流到每分钟一条。
		now := time.Now().UnixNano()
		if last := s.lastDropWarn.Load(); now-last > int64(time.Minute) && s.lastDropWarn.CompareAndSwap(last, now) {
			log.Printf("用量库队列已满，开始丢弃用量记录（累计丢弃 %d 条）；"+
				"写入跟不上请求量，可调大 telemetry.usage_db 所在磁盘或缩短保留期", total)
		}
	}
}

func (s *Store) loop() {
	defer s.wg.Done()
	ticker := time.NewTicker(flushEvery)
	defer ticker.Stop()

	var prune *time.Ticker
	var pruneC <-chan time.Time
	if s.retention > 0 {
		prune = time.NewTicker(pruneEvery)
		pruneC = prune.C
		defer prune.Stop()
	}

	batch := make([]telemetry.DecisionRecord, 0, batchSize)
	flush := func() {
		if len(batch) == 0 {
			return
		}
		s.writeBatch(batch)
		batch = batch[:0]
	}

	for {
		select {
		case rec := <-s.ch:
			batch = append(batch, rec)
			if len(batch) >= batchSize {
				flush()
			}
		case <-ticker.C:
			flush()
		case <-pruneC:
			s.prune(time.Now())
		case <-s.done:
			// 退出前把队列里已有的记录写掉，避免丢最后一批。
			for {
				select {
				case rec := <-s.ch:
					batch = append(batch, rec)
					if len(batch) >= batchSize {
						flush()
					}
					continue
				default:
				}
				break
			}
			flush()
			return
		}
	}
}

func (s *Store) writeBatch(batch []telemetry.DecisionRecord) {
	ctx, cancel := context.WithTimeout(context.Background(), writeTimeout)
	defer cancel()

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		log.Printf("用量库开启事务失败（丢弃 %d 条）: %v", len(batch), err)
		s.written.Add(int64(len(batch)))
		return
	}
	stmt, err := tx.PrepareContext(ctx, `INSERT OR REPLACE INTO usage_records (
	  request_id, ts, client, agent, protocol, requested_model, model, provider, tier, mode,
	  complexity, input_tokens, output_tokens, cache_read_tokens, total_tokens, cost, list_cost,
	  status, error, ttft_ms, duration_ms, attempts, usage_estimated, cache_hit,
	  prefix_hash, prefix_state, prefix_break, shadow_model, absorbed,
	  switched_from, sticky_hit, session, kind, unpriced
	) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`)
	if err != nil {
		_ = tx.Rollback()
		log.Printf("用量库准备语句失败（丢弃 %d 条）: %v", len(batch), err)
		s.written.Add(int64(len(batch)))
		return
	}
	defer stmt.Close()

	for _, rec := range batch {
		absorbed, _ := json.Marshal(rec.Absorbed)
		if _, err := stmt.ExecContext(ctx,
			rec.RequestID, rec.TS.UnixMilli(), rec.Client, rec.Agent, rec.Protocol,
			rec.RequestedModel, rec.Decision.Model, rec.Decision.Provider, rec.Decision.Tier, rec.Decision.Mode,
			rec.Decision.Complexity, rec.InputTokens, rec.OutputTokens, rec.CacheRead, rec.TotalTokens, rec.Cost, rec.ListCost,
			rec.Status, rec.Error, rec.TTFTMs, rec.DurationMs, rec.Attempts, boolInt(rec.UsageEstimated), boolInt(rec.CacheHit),
			rec.PrefixHash, rec.Decision.PrefixState, rec.Decision.PrefixBreak, rec.Decision.ShadowModel, string(absorbed),
			rec.Decision.SwitchedFrom, boolInt(rec.Decision.Sticky), rec.Session, rec.Kind, boolInt(rec.Unpriced),
		); err != nil {
			log.Printf("用量库写入 %s 失败: %v", rec.RequestID, err)
		}
	}
	if err := tx.Commit(); err != nil {
		log.Printf("用量库提交失败（%d 条）: %v", len(batch), err)
	}
	s.written.Add(int64(len(batch)))
}

// Prune 删除早于 now-retention 的记录。retention 为 0 时不做任何事。
func (s *Store) Prune(ctx context.Context, now time.Time) (int64, error) {
	if s == nil || s.retention <= 0 {
		return 0, nil
	}
	return s.pruneAt(ctx, now)
}

func (s *Store) prune(now time.Time) {
	ctx, cancel := context.WithTimeout(context.Background(), writeTimeout)
	defer cancel()
	if _, err := s.pruneAt(ctx, now); err != nil {
		log.Printf("用量库清理失败: %v", err)
	}
}

func (s *Store) pruneAt(ctx context.Context, now time.Time) (int64, error) {
	cutoff := now.Add(-s.retention).UnixMilli()
	res, err := s.db.ExecContext(ctx, `DELETE FROM usage_records WHERE ts < ?`, cutoff)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// WaitIdle 等到已排队的记录全部处理完（或超时）。用于测试与优雅关闭。
func (s *Store) WaitIdle(timeout time.Duration) bool {
	if s == nil {
		return true
	}
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if s.written.Load() >= s.enqueued.Load() {
			return true
		}
		time.Sleep(10 * time.Millisecond)
	}
	return false
}

// Dropped 返回因队列满而丢弃的记录数。
func (s *Store) Dropped() int64 {
	if s == nil {
		return 0
	}
	return s.dropped.Load()
}

// Close 停止后台写入并关闭数据库。
func (s *Store) Close() error {
	if s == nil {
		return nil
	}
	select {
	case <-s.done:
	default:
		close(s.done)
	}
	s.wg.Wait()
	if s.roDB != nil {
		_ = s.roDB.Close()
	}
	return s.db.Close()
}

func boolInt(v bool) int {
	if v {
		return 1
	}
	return 0
}
