#!/usr/bin/env python3
"""质量回归：对回归集逐条跑「路由结果」与「全强模型基线」，盲评后出报表。

回归集是 JSON Lines，每行一条用例：
    {"id": "case-001", "prompt": "用 Python 写一个二分查找"}
    {"id": "case-002", "messages": [{"role": "user", "content": "..."}], "tools": [...], "max_tokens": 1024}

路由结果用 model=auto（客户端实际会发的模型名），基线用 model=auto:strong。
两者实际选中的模型从 X-GW-Decision 响应头读取；成本从决策日志按 request_id 关联。

用法示例：
    python3 scripts/regression.py --cases regression/cases.jsonl --decision-log logs/decision.jsonl
    python3 scripts/regression.py --cases regression/cases.jsonl --limit 20 --output results.jsonl

退出码：0 正常；1 未达到门槛；2 输入或配置错误。
"""

from __future__ import annotations

import argparse
import json
import os
import sys
from concurrent.futures import ThreadPoolExecutor
from typing import Any

import gwjudge
from gwjudge import Case, Gateway, GatewayError

EXIT_OK, EXIT_THRESHOLD, EXIT_INPUT = 0, 1, 2


def normalize_case(raw: dict[str, Any], index: int) -> dict[str, Any]:
    """把一行用例规整成统一结构。"""
    case_id = str(raw.get("id") or f"case-{index:04d}")
    messages = raw.get("messages")
    if not messages:
        prompt = raw.get("prompt")
        if not isinstance(prompt, str) or not prompt.strip():
            raise ValueError(f"用例 {case_id} 既没有 messages 也没有 prompt")
        messages = [{"role": "user", "content": prompt}]
    return {
        "id": case_id,
        "messages": messages,
        "tools": raw.get("tools") or None,
        "max_tokens": raw.get("max_tokens"),
        "temperature": raw.get("temperature"),
        "bucket": str(raw.get("bucket", "")),
    }


def call_side(gw: Gateway, case: dict[str, Any], model: str, request_id: str) -> dict[str, Any]:
    """调用网关一次，返回输出、用量与实际选中的模型。"""
    body, headers = gw.chat(
        model,
        case["messages"],
        tools=case["tools"],
        temperature=case["temperature"],
        max_tokens=case["max_tokens"],
        headers={"X-GW-Cache": "off"},
        request_id=request_id,
    )
    choices = body.get("choices") or []
    if not choices:
        raise GatewayError(f"网关响应没有 choices（request_id={request_id}）")
    choice = choices[0]
    usage = body.get("usage") or {}
    decision = gwjudge.decode_decision(headers.get("x-gw-decision", ""))
    return {
        "output": gwjudge.message_to_output(choice.get("message") or {}, choice.get("finish_reason")),
        "input_tokens": int(usage.get("prompt_tokens") or 0),
        "output_tokens": int(usage.get("completion_tokens") or 0),
        "model": str(decision.get("model") or body.get("model") or ""),
        "bucket": str(decision.get("bucket") or ""),
    }


def run_case(gw: Gateway, case: dict[str, Any], routed_model: str, baseline_model: str, judge_model: str) -> dict[str, Any]:
    """跑一条用例：路由调用 + 基线调用 + 盲评。"""
    base_id = f"reg-{gwjudge.slug(case['id'])}"
    routed = call_side(gw, case, routed_model, base_id + "-routed")
    baseline = call_side(gw, case, baseline_model, base_id + "-base")

    task = gwjudge.build_task_text(case["messages"], case["tools"])
    verdict = gwjudge.judge_pair(gw, case["id"], task, routed["output"], baseline["output"], judge_model)
    return {
        "id": case["id"],
        "bucket": case["bucket"] or routed["bucket"],
        "routed_request_id": base_id + "-routed",
        "base_request_id": base_id + "-base",
        "routed": routed,
        "baseline": baseline,
        "verdict": verdict.winner,
        "reason": verdict.reason,
        "swapped": verdict.swapped,
        "judge_error": verdict.error,
    }


def parse_args(argv: list[str] | None) -> argparse.Namespace:
    parser = argparse.ArgumentParser(description="质量回归：路由结果 vs 全强模型基线")
    parser.add_argument("--cases", required=True, help="回归集 JSONL 路径")
    parser.add_argument("--routed-model", default="auto", help="路由结果使用的模型名（客户端实际会发的）")
    parser.add_argument("--baseline-model", default="auto:strong", help="基线使用的模型名")
    parser.add_argument("--decision-log", help="决策日志路径，用于按 request_id 关联实际成本")
    parser.add_argument("--concurrency", type=int, default=4, help="并发用例数")
    gwjudge.add_common_args(parser)
    return parser.parse_args(argv)


def main(argv: list[str] | None = None) -> int:
    args = parse_args(argv)

    try:
        raw_cases = gwjudge.load_jsonl(args.cases)
        cases = [normalize_case(raw, i) for i, raw in enumerate(raw_cases, 1)]
    except (OSError, ValueError) as exc:
        print(f"错误: {exc}", file=sys.stderr)
        return EXIT_INPUT
    if args.limit > 0:
        cases = cases[: args.limit]
    if not cases:
        print("错误: 回归集为空", file=sys.stderr)
        return EXIT_INPUT

    key = os.environ.get(args.key_env, "")
    if not key:
        print(f"错误: 环境变量 {args.key_env} 未设置", file=sys.stderr)
        return EXIT_INPUT
    gw = Gateway(args.gateway, key)

    results: list[dict[str, Any]] = []
    failures = 0
    workers = max(1, args.concurrency)

    def guarded(case: dict[str, Any]) -> dict[str, Any] | None:
        try:
            return run_case(gw, case, args.routed_model, args.baseline_model, args.judge_model)
        except GatewayError as exc:
            print(f"用例 {case['id']} 失败: {exc}", file=sys.stderr)
            return None

    with ThreadPoolExecutor(max_workers=workers) as pool:
        for res in pool.map(guarded, cases):
            if res is None:
                failures += 1
                continue
            results.append(res)

    if not results:
        print("错误: 所有用例都调用失败", file=sys.stderr)
        return EXIT_INPUT

    # 成本来自决策日志：网关按实际 usage 与峰谷价计算，比脚本自行估算准确。
    costs: dict[str, dict[str, Any]] = {}
    if args.decision_log:
        wanted = {r["routed_request_id"] for r in results} | {r["base_request_id"] for r in results}
        try:
            costs = gwjudge.wait_for_decisions(args.decision_log, wanted)
        except (OSError, ValueError) as exc:
            print(f"错误: 读决策日志失败: {exc}", file=sys.stderr)
            return EXIT_INPUT

    summary_cases: list[Case] = []
    same_model = 0
    for r in results:
        routed_log = costs.get(r["routed_request_id"], {})
        base_log = costs.get(r["base_request_id"], {})
        if r["routed"]["model"] and r["routed"]["model"] == r["baseline"]["model"]:
            same_model += 1
        summary_cases.append(Case(
            case_id=r["id"],
            primary_model=r["routed"]["model"],
            shadow_model=r["baseline"]["model"],
            bucket=r["bucket"],
            verdict=r["verdict"],
            primary_cost=float(routed_log.get("cost") or 0.0),
            shadow_cost=float(base_log.get("cost") or 0.0),
            primary_input=r["routed"]["input_tokens"],
            primary_output=r["routed"]["output_tokens"],
            shadow_input=r["baseline"]["input_tokens"],
            shadow_output=r["baseline"]["output_tokens"],
        ))
        r["routed_cost"] = routed_log.get("cost")
        r["baseline_cost"] = base_log.get("cost")

    summary = gwjudge.summarize(summary_cases)
    notes = [
        f"回归集 {args.cases}：共 {len(cases)} 条，成功 {len(results)} 条，调用失败 {failures} 条。",
        f"路由模型 {args.routed_model}，基线模型 {args.baseline_model}，评审模型 {args.judge_model}。",
    ]
    if same_model:
        notes.append(
            f"有 {same_model} 条用例的路由结果与基线选中了同一个模型"
            "（strong_only 模式下 auto 等价 auto:strong；complexity 模式下效用打分也可能仍偏向强模型），"
            "这些用例对质量与成本对比没有信息量。"
        )
    if not args.decision_log:
        notes.append("未提供 --decision-log：成本列为 0，成本削减率不可用。")
    elif len(costs) < 2 * len(results):
        notes.append(f"决策日志中只找到 {len(costs)} / {2 * len(results)} 条记录，部分成本缺失。")

    report = gwjudge.format_report(summary, "质量回归报表", notes)

    if args.output:
        try:
            gwjudge.write_jsonl(args.output, results)
        except OSError as exc:
            print(f"错误: 写 {args.output} 失败: {exc}", file=sys.stderr)
            return EXIT_INPUT
    if args.report:
        try:
            with open(args.report, "w", encoding="utf-8") as f:
                f.write(report + "\n")
        except OSError as exc:
            print(f"错误: 写 {args.report} 失败: {exc}", file=sys.stderr)
            return EXIT_INPUT
    else:
        print(report)

    problems = gwjudge.check_thresholds(summary, args.min_quality_keep, args.min_cost_reduction)
    for p in problems:
        print(f"未达标: {p}", file=sys.stderr)
    return EXIT_THRESHOLD if problems else EXIT_OK


if __name__ == "__main__":
    try:
        sys.exit(main())
    except GatewayError as exc:
        print(f"错误: {exc}", file=sys.stderr)
        sys.exit(EXIT_INPUT)
    except KeyboardInterrupt:
        print("已中断", file=sys.stderr)
        sys.exit(EXIT_INPUT)
