#!/usr/bin/env python3
"""质量校准：用锚点法给各模型打绝对质量分，替换配置里的占位值。

问题：路由的效用打分里 quality 占 0.45，是权重最大的一项（§5.4），
但 `configs/config.example.yaml` 里的 quality 全是占位值——「有测量依据」
这件事不解决，硬过滤的下限（min_quality）就没有意义。

方法（锚点法 + 成对盲评）：
  1. 每条用例，每个模型独立作答一次（temperature=0，关闭缓存）。
  2. 选一个锚点模型（默认最强档 deepseek-v4-pro）作为参照系。
  3. 对每个模型的输出，与锚点输出做**盲评**（位置按 case_id 哈希交换，
     消除位置偏置，复用 gwjudge 的评审提示词与 JSON 解析）。
  4. 得到每个模型相对锚点的胜率：keep = (胜 + 0.5 × 平) / 已评审数。
  5. 锚点自身的 keep 定义为 0.5（与「打平」等价），其余模型按 keep 归一化，
     映射到配置里的 quality 刻度。

第 5 步的映射口径（可解释、可复算）：
  - 锚点模型固定映射到 1.00（它就是刻度上界）。
  - 其余模型映射到 anchor_floor + keep × (1.00 - anchor_floor)，
    其中 anchor_floor 是「明显不如锚点」的下限，默认 0.50。
  - 也就是说 keep=0 的模型拿 0.50，keep=1 的模型拿 1.00。

为什么不直接用两两比较 + Bradley-Terry：
  BT 需要模型数 ≥ 3 且比较图连通才有唯一解；4 个模型两两比较是 6 组、
  12 次评审（每组两个方向），成本是锚点法的 3 倍。
  锚点法只做「每个模型 vs 锚点」共 3 组，用一个参照系换取成本。
  代价是失去了模型之间的直接可比性，只保证「都跟锚点比过」。
  校准集变大后可以换 BT，脚本届时再扩展。

用法示例：
    python3 scripts/quality_calibrate.py --cases regression/cases.jsonl
    python3 scripts/quality_calibrate.py --cases regression/cases.jsonl --dry-run
    python3 scripts/quality_calibrate.py --cases regression/cases.jsonl \
        --models MiniMax-M4,MiniMax-M3.1-Flash,deepseek-v4-pro,deepseek-flash \
        --anchor deepseek-v4-pro --output calibration.jsonl

退出码：0 正常；1 评审失败率过高；2 输入或配置错误。
"""

from __future__ import annotations

import argparse
import json
import os
import sys
import urllib.error
from concurrent.futures import ThreadPoolExecutor
from dataclasses import dataclass, field
from typing import Any

import gwjudge
from gwjudge import Gateway, GatewayError, bootstrap_ci, load_jsonl, write_jsonl

EXIT_OK, EXIT_FAILED, EXIT_INPUT = 0, 1, 2

# 默认参与校准的模型：四个模型池成员。
DEFAULT_MODELS = [
    "MiniMax-M4",
    "MiniMax-M3.1-Flash",
    "deepseek-v4-pro",
    "deepseek-flash",
]

# 默认锚点：strong 档里质量最高的那个，作为刻度上界。
DEFAULT_ANCHOR = "deepseek-v4-pro"

# 生成答案时的 token 上限。
#
# 上游的 max_tokens 覆盖「输出 + 思维链」两部分（实测 MiniMax-M4 在
# max_tokens=8192 时思维链吃掉 37738 字符、content 为空、finish_reason=length），
# 所以这里给足预算，并统一把 reasoning_effort 压到 low。
GEN_MAX_TOKENS = 16384

# 统一的推理档位。四个模型的默认推理强度差别很大（M4 常开且很长，
# Flash 几乎不推理），不统一的话比较的是「推理风格」而不是「能力」。
GEN_REASONING_EFFORT = "low"

# 评审时的 token 上限，评审只需要输出一个短 JSON。
JUDGE_MAX_TOKENS = 400


@dataclass
class Answer:
    """某模型在某条用例上的作答。"""

    case_id: str
    bucket: str
    model: str
    output: dict[str, Any] | None = None
    error: str = ""
    input_tokens: int = 0
    output_tokens: int = 0
    cost: float = 0.0
    duration_ms: int = 0


@dataclass
class PairResult:
    """某模型与锚点在某条用例上的盲评结果。"""

    case_id: str
    bucket: str
    model: str
    anchor: str
    winner: str = "unjudged"  # model | anchor | tie | unjudged
    reason: str = ""
    error: str = ""


def build_messages(case: dict[str, Any]) -> list[dict[str, Any]]:
    """把用例规整成 messages。"""
    if case.get("messages"):
        return case["messages"]
    return [{"role": "user", "content": case.get("prompt", "")}]


def ask_model(
    gw: Gateway,
    case: dict[str, Any],
    model: str,
    max_tokens: int = GEN_MAX_TOKENS,
) -> Answer:
    """让一个模型回答一条用例。失败不抛异常，记 error 由上层统计。"""
    case_id = str(case.get("id", ""))
    bucket = str(case.get("bucket", ""))
    ans = Answer(case_id=case_id, bucket=bucket, model=model)
    try:
        body, headers = gw.chat(
            model,
            build_messages(case),
            temperature=0,
            max_tokens=max_tokens,
            # 统一推理档位，否则比的是推理风格而不是能力。
            reasoning_effort=GEN_REASONING_EFFORT,
            # 关闭 L1 缓存：同一模型对同一条用例只问一次，但不同模型之间
            # 缓存键不同；关掉是为了保证每次都真的打到上游。
            headers={"X-GW-Cache": "off"},
        )
    except GatewayError as exc:
        ans.error = str(exc)
        return ans

    choices = body.get("choices") or []
    message = (choices[0].get("message") or {}) if choices else {}
    content = message.get("content") or ""
    if not content.strip():
        ans.error = "模型返回空内容（max_tokens 可能被 reasoning 吃光）"
        return ans

    ans.output = gwjudge.message_to_output(message, choices[0].get("finish_reason"))
    usage = body.get("usage") or {}
    ans.input_tokens = int(usage.get("prompt_tokens") or 0)
    ans.output_tokens = int(usage.get("completion_tokens") or 0)
    # 成本从 X-GW-Decision 响应头读：订阅额度内的模型成本记 0，
    # 按量的按实际价格记（§6.5）。这让校准本身的开销可归因。
    decision = gwjudge.decode_decision(headers.get("x-gw-decision", ""))
    ans.cost = float(decision.get("estimated_cost") or 0.0)
    return ans


def judge_against_anchor(
    gw: Gateway,
    case: dict[str, Any],
    answer: Answer,
    anchor_answer: Answer,
    judge_model: str,
) -> PairResult:
    """把「候选模型输出」与「锚点输出」交给评审模型盲评。"""
    res = PairResult(
        case_id=answer.case_id,
        bucket=answer.bucket,
        model=answer.model,
        anchor=anchor_answer.model,
    )
    task_text = gwjudge.build_task_text(build_messages(case), case.get("tools"))
    verdict = gwjudge.judge_pair(
        gw,
        answer.case_id,
        task_text,
        answer.output,
        anchor_answer.output,
        judge_model,
    )
    # judge_pair 返回的是通用评审语义：primary = 主输出（候选模型）、
    # shadow = 基线输出（锚点）。校准要的 winner 是 model/anchor/tie。
    if verdict.winner == "primary":
        res.winner = "model"
    elif verdict.winner == "shadow":
        res.winner = "anchor"
    else:
        res.winner = verdict.winner  # tie | unjudged
    res.reason = verdict.reason
    res.error = verdict.error
    return res


def map_to_quality(keep: float, anchor_floor: float) -> float:
    """把相对锚点的胜率映射成配置里的 quality 分。

    锚点固定 1.00；其余模型按 keep 线性映射到 [anchor_floor, 1.00]。
    """
    if keep is None:
        return anchor_floor
    return anchor_floor + keep * (1.0 - anchor_floor)


def summarize(
    results: list[PairResult],
    answers: list[Answer],
    anchor: str,
    anchor_floor: float,
) -> dict[str, Any]:
    """按模型汇总胜率并映射成 quality 分。"""
    by_model: dict[str, list[PairResult]] = {}
    for r in results:
        by_model.setdefault(r.model, []).append(r)

    cost_by_model: dict[str, float] = {}
    tokens_by_model: dict[str, tuple[int, int]] = {}
    for a in answers:
        cost_by_model[a.model] = cost_by_model.get(a.model, 0.0) + a.cost
        inp, out = tokens_by_model.get(a.model, (0, 0))
        tokens_by_model[a.model] = (inp + a.input_tokens, out + a.output_tokens)

    models: list[dict[str, Any]] = []
    for model, rs in by_model.items():
        judged = [r for r in rs if r.winner in ("model", "anchor", "tie")]
        wins = sum(1 for r in judged if r.winner == "model")
        ties = sum(1 for r in judged if r.winner == "tie")
        losses = sum(1 for r in judged if r.winner == "anchor")
        keep = (wins + 0.5 * ties) / len(judged) if judged else None
        ci = bootstrap_ci(
            [1.0 if r.winner == "model" else 0.5 if r.winner == "tie" else 0.0 for r in judged]
        ) if judged else (0.0, 0.0)
        inp, out = tokens_by_model.get(model, (0, 0))
        models.append({
            "model": model,
            "cases": len(rs),
            "judged": len(judged),
            "unjudged": len(rs) - len(judged),
            "win": wins,
            "tie": ties,
            "loss": losses,
            "keep_vs_anchor": keep,
            "keep_ci95": [ci[0], ci[1]],
            "quality": map_to_quality(keep, anchor_floor) if model != anchor else 1.0,
            "input_tokens": inp,
            "output_tokens": out,
            "cost_yuan": cost_by_model.get(model, 0.0),
        })

    models.sort(key=lambda m: (-(m["quality"] or 0), m["model"]))
    return {
        "anchor": anchor,
        "anchor_floor": anchor_floor,
        "models": models,
        "total_answers": len(answers),
        "failed_answers": sum(1 for a in answers if a.error),
    }


def format_report(summary: dict[str, Any], notes: list[str] | None = None) -> str:
    """把校准结果渲染成可读报表。"""
    lines: list[str] = []
    anchor = summary["anchor"]
    lines.append(f"质量校准结果（锚点：{anchor}，下限 {summary['anchor_floor']:.2f}）")
    lines.append("")
    lines.append(f"{'模型':<22}{'评审数':>6}{'胜':>5}{'平':>5}{'负':>5}"
                 f"{'胜率':>9}{'quality':>10}{'输出 token':>12}{'成本(元)':>10}")
    lines.append("-" * 88)
    for m in summary["models"]:
        keep = m["keep_vs_anchor"]
        keep_s = f"{keep:.3f}" if keep is not None else "—"
        ci = m["keep_ci95"]
        ci_s = f" [{ci[0]:.2f},{ci[1]:.2f}]" if m["judged"] else ""
        lines.append(
            f"{m['model']:<22}{m['judged']:>6}{m['win']:>5}{m['tie']:>5}{m['loss']:>5}"
            f"{keep_s + ci_s:>9}{m['quality']:>10.3f}{m['output_tokens']:>12}"
            f"{m['cost_yuan']:>10.4f}"
        )
    lines.append("")
    lines.append(f"作答 {summary['total_answers']} 次，失败 {summary['failed_answers']} 次，"
                 f"总成本 {sum(m['cost_yuan'] for m in summary['models']):.4f} 元")
    if notes:
        lines.append("")
        for n in notes:
            lines.append(f"注：{n}")
    return "\n".join(lines)


def parse_args(argv: list[str]) -> argparse.Namespace:
    p = argparse.ArgumentParser(description="质量校准：用锚点盲评给模型打质量分")
    p.add_argument("--cases", required=True, help="回归集 JSONL 路径")
    p.add_argument("--base-url", default=os.environ.get("GW_BASE_URL", "http://127.0.0.1:10008/v1"))
    p.add_argument("--api-key", default=os.environ.get("GATEWAY_API_KEY", ""))
    p.add_argument("--models", default=",".join(DEFAULT_MODELS), help="参与校准的模型，逗号分隔")
    p.add_argument("--anchor", default=DEFAULT_ANCHOR, help="锚点模型（刻度上界）")
    p.add_argument("--judge-model", default="auto:strong", help="评审模型（经网关路由）")
    p.add_argument("--anchor-floor", type=float, default=0.50,
                   help="映射下限：keep=0 的模型拿到的 quality")
    p.add_argument("--limit", type=int, default=0, help="只用前 N 条用例（调试用）")
    p.add_argument("--workers", type=int, default=4, help="并发数")
    p.add_argument("--output", default="", help="把逐条评审结果写到 JSONL")
    p.add_argument("--dry-run", action="store_true", help="只读用例并打印计划，不发请求")
    p.add_argument("--max-failed-ratio", type=float, default=0.2,
                   help="评审失败率超过该比例视为校准失败")
    p.add_argument("--gen-timeout", type=float, default=600.0, help="单次作答的超时秒数")
    p.add_argument("--judge-timeout", type=float, default=120.0, help="单次评审的超时秒数")
    return p.parse_args(argv)


def main(argv: list[str]) -> int:
    args = parse_args(argv)
    if not args.api_key and not args.dry_run:
        print("错误：需要 --api-key 或环境变量 GATEWAY_API_KEY", file=sys.stderr)
        return EXIT_INPUT

    try:
        cases = load_jsonl(args.cases)
    except Exception as exc:
        print(f"错误：读取回归集失败：{exc}", file=sys.stderr)
        return EXIT_INPUT
    if args.limit > 0:
        cases = cases[: args.limit]
    if not cases:
        print("错误：回归集为空", file=sys.stderr)
        return EXIT_INPUT

    models = [m.strip() for m in args.models.split(",") if m.strip()]
    if args.anchor not in models:
        print(f"错误：锚点 {args.anchor} 不在模型列表里", file=sys.stderr)
        return EXIT_INPUT

    if args.dry_run:
        print(f"回归集 {len(cases)} 条，模型 {len(models)} 个，锚点 {args.anchor}")
        print(f"计划评审 {len(cases) * (len(models) - 1)} 次（每模型 vs 锚点）")
        for c in cases[:5]:
            print(f"  {c.get('id')} [{c.get('bucket')}] {str(c.get('prompt'))[:50]}...")
        return EXIT_OK

    # 作答与评审用不同的超时：作答要跑完整推理（可能几分钟），
    # 评审只要一个短 JSON，超时短一点能让失败的评审尽快暴露而不是卡住整轮。
    gw = Gateway(args.base_url, args.api_key, timeout=args.gen_timeout)
    judge_gw = Gateway(args.base_url, args.api_key, timeout=args.judge_timeout)

    # 第一步：每个模型对每条用例独立作答。
    print(f"第一步：{len(models)} 个模型 × {len(cases)} 条用例 = "
          f"{len(models) * len(cases)} 次作答", file=sys.stderr)

    def do_answer(job: tuple[dict[str, Any], str]) -> Answer:
        case, model = job
        try:
            return ask_model(gw, case, model)
        except Exception as exc:  # 超时与网络异常都算这一条作答失败
            ans = Answer(
                case_id=str(case.get("id", "")),
                bucket=str(case.get("bucket", "")),
                model=model,
            )
            ans.error = f"{type(exc).__name__}: {exc}"[:200]
            return ans

    jobs = [(c, m) for c in cases for m in models]
    with ThreadPoolExecutor(max_workers=max(1, args.workers)) as pool:
        answers = list(pool.map(do_answer, jobs))

    failed = [a for a in answers if a.error]
    if failed:
        print(f"  作答失败 {len(failed)} 次，示例：{failed[0].error[:100]}", file=sys.stderr)
    # 按 (case_id, model) 索引。
    answer_index = {(a.case_id, a.model): a for a in answers}

    # 第二步：候选模型 vs 锚点，逐条盲评。
    print(f"第二步：{len(cases) * (len(models) - 1)} 次盲评", file=sys.stderr)

    def do_judge(job: tuple[dict[str, Any], str]) -> PairResult | None:
        case, model = job
        case_id = str(case.get("id", ""))
        cand = answer_index.get((case_id, model))
        anc = answer_index.get((case_id, args.anchor))
        if cand is None or anc is None or cand.output is None or anc.output is None:
            return None
        try:
            return judge_against_anchor(judge_gw, case, cand, anc, args.judge_model)
        except Exception as exc:  # 超时与网络异常都算这一条评审失败
            res = PairResult(
                case_id=case_id, bucket=cand.bucket, model=model, anchor=args.anchor,
            )
            res.error = f"{type(exc).__name__}: {exc}"[:200]
            return res

    judge_jobs = [(c, m) for c in cases for m in models if m != args.anchor]
    with ThreadPoolExecutor(max_workers=max(1, args.workers)) as pool:
        results = [r for r in pool.map(do_judge, judge_jobs) if r is not None]

    unjudged = [r for r in results if r.winner == "unjudged"]
    if unjudged:
        print(f"  评审失败 {len(unjudged)} 次，示例：{unjudged[0].error[:100]}", file=sys.stderr)

    summary = summarize(results, answers, args.anchor, args.anchor_floor)
    print()
    print(format_report(summary))

    if args.output:
        rows = [
            {
                "case_id": r.case_id,
                "bucket": r.bucket,
                "model": r.model,
                "anchor": r.anchor,
                "winner": r.winner,
                "reason": r.reason,
                "error": r.error,
            }
            for r in results
        ]
        write_jsonl(args.output, rows)
        print(f"\n逐条结果已写入 {args.output}")

    # 评审失败率过高说明这轮数据不可用，不能拿去改配置。
    judged_total = sum(m["judged"] for m in summary["models"])
    fail_ratio = 1.0 - judged_total / max(1, len(results))
    if fail_ratio > args.max_failed_ratio:
        print(f"\n评审失败率 {fail_ratio:.1%} 超过阈值 {args.max_failed_ratio:.1%}，"
              f"本轮结果不可用于校准配置", file=sys.stderr)
        return EXIT_FAILED
    return EXIT_OK


if __name__ == "__main__":
    sys.exit(main(sys.argv[1:]))
