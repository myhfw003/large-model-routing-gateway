package usage

import (
	"context"
	"fmt"
	"time"
)

// BudgetTotal 是预算回填所需的一条汇总量：某个 (client, agent) 在某个模型上的用量。
type BudgetTotal struct {
	Client   string
	Agent    string
	Provider string
	Model    string
	Tokens   int64
	Cost     float64
}

// BudgetTotals 汇总 since 之后的用量（按 client/agent/provider/model 分组），
// 供网关启动时回填日/周预算，重启后预算不归零。
//
// Tokens 是「未命中缓存的输入 + 输出」，与实时结算口径一致；
// Cost 优先取挂牌价估算（含订阅模型），老记录没有 list_cost 时退回 cost。
func (s *Store) BudgetTotals(ctx context.Context, since time.Time) ([]BudgetTotal, error) {
	if s == nil || s.roDB == nil {
		return nil, ErrUnavailable
	}
	const q = `SELECT client, agent, provider, model,
  SUM(CASE WHEN input_tokens > cache_read_tokens THEN input_tokens - cache_read_tokens ELSE 0 END + output_tokens),
  SUM(CASE WHEN list_cost > 0 THEN list_cost ELSE cost END)
  FROM usage_records WHERE ts >= ? GROUP BY client, agent, provider, model`
	rows, err := s.roDB.QueryContext(ctx, q, since.UnixMilli())
	if err != nil {
		return nil, fmt.Errorf("查询预算用量合计: %w", err)
	}
	defer rows.Close()
	var out []BudgetTotal
	for rows.Next() {
		var t BudgetTotal
		if err := rows.Scan(&t.Client, &t.Agent, &t.Provider, &t.Model, &t.Tokens, &t.Cost); err != nil {
			return nil, fmt.Errorf("读取预算用量合计: %w", err)
		}
		out = append(out, t)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("读取预算用量合计: %w", err)
	}
	return out, nil
}
