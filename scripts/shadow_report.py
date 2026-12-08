#!/usr/bin/env python3
"""影子流量质量报表：读网关的影子对比日志，盲评后输出质量保持率与成本削减率。

用法示例：
    python3 scripts/shadow_report.py --log logs/shadow.jsonl --output results.jsonl
    python3 scripts/shadow_report.py --log logs/shadow.jsonl --no-judge      # 只看成本与用量
    python3 scripts/shadow_report.py --log logs/shadow.jsonl --min-quality-keep 0.95

退出码：0 正常；1 未达到 --min-quality-keep / --min-cost-reduction 门槛；2 输入或配置错误。
"""

from __future__ import annotations

import argparse
import os
import sys
from concurrent.futures import ThreadPoolExecutor
from typing import Any

import gwjudge
from gwjudge import Case, Gateway, GatewayError

EXIT_OK, EXIT_THRESHOLD, EXIT_INPUT = 0, 1, 2


def has_content(record: dict[str, Any]) -> bool:
    """两侧都要有输出原文才可评审。"""
    for side in ("primary", "shadow"):
        output = (record.get(side) or {}).get("output")
        if not output:
            return False
        if not (output.get("text") or output.get("tool_calls")):
            return False
    return True


def side_field(record: dict[str, Any], side: str, name: str, default: Any = 0) -> Any:
    value = (record.get(side) or {}).get(name, default)
    return default if value is None else value


def to_case(record: dict[str, Any]) -> Case:
    return Case(
        case_id=str(record.get("request_id", "")),
        primary_model=str(record.get("primary_model", "")),
        shadow_model=str(record.get("shadow_model", "")),
        bucket=str(record.get("bucket", "")),
        agent=str(record.get("agent", "")),
        primary_cost=float(side_field(record, "primary", "cost")),
        shadow_cost=float(side_field(record, "shadow", "cost")),
        primary_window_pct=float(side_field(record, "primary", "window_pct")),
        shadow_window_pct=float(side_field(record, "shadow", "window_pct")),
        primary_input=int(side_field(record, "primary", "input_tokens")),
        primary_output=int(side_field(record, "primary", "output_tokens")),
        shadow_input=int(side_field(record, "shadow", "input_tokens")),
        shadow_output=int(side_field(record, "shadow", "output_tokens")),
    )


def evaluate(gw: Gateway | None, record: dict[str, Any], judge_model: str) -> tuple[Case, dict[str, Any]]:
    case = to_case(record)
    detail: dict[str, Any] = {
        "request_id": case.case_id,
        "ts": record.get("ts"),
        "agent": case.agent,
        "bucket": case.bucket,
        "primary_model": case.primary_model,
        "shadow_model": case.shadow_model,
        "primary_cost": case.primary_cost,
        "shadow_cost": case.shadow_cost,
        "primary_window_pct": case.primary_window_pct,
        "shadow_window_pct": case.shadow_window_pct,
    }
    if gw is None:
        return case, detail

    task = gwjudge.build_task_text(record.get("prompt"), record.get("tools"))
    verdict = gwjudge.judge_pair(
        gw, case.case_id, task,
        (record.get("primary") or {}).get("output"),
        (record.get("shadow") or {}).get("output"),
        judge_model,
    )
    case.verdict = verdict.winner
    detail.update({
        "verdict": verdict.winner,
        "reason": verdict.reason,
        "swapped": verdict.swapped,
        "judge_error": verdict.error,
    })
    return case, detail


def parse_args(argv: list[str] | None) -> argparse.Namespace:
    parser = argparse.ArgumentParser(description="影子流量质量报表")
    parser.add_argument("--log", default="logs/shadow.jsonl", help="影子对比日志路径")
    parser.add_argument("--since", help="只统计该时间之后的记录（ISO 8601，如 2026-12-07T00:00:00Z）")
    parser.add_argument("--no-judge", action="store_true", help="不调用评审模型，只汇总成本与用量")
    parser.add_argument("--concurrency", type=int, default=4, help="并发评审数")
    gwjudge.add_common_args(parser)
    return parser.parse_args(argv)


def main(argv: list[str] | None = None) -> int:
    args = parse_args(argv)

    try:
        records = gwjudge.load_jsonl(args.log)
    except (OSError, ValueError) as exc:
        print(f"错误: {exc}", file=sys.stderr)
        return EXIT_INPUT

    if args.since:
        records = [r for r in records if str(r.get("ts", "")) >= args.since]

    # 同一 request_id 只保留最后一条（重放或日志轮转可能重复）。
    deduped: dict[str, dict[str, Any]] = {}
    for r in records:
        deduped[str(r.get("request_id", ""))] = r
    records = list(deduped.values())

    status_count: dict[str, int] = {}
    usable: list[dict[str, Any]] = []
    for r in records:
        status = str(r.get("status", "unknown"))
        status_count[status] = status_count.get(status, 0) + 1
        if status == "ok" and has_content(r):
            usable.append(r)
    if args.limit > 0:
        usable = usable[: args.limit]

    gw: Gateway | None = None
    if not args.no_judge and usable:
        key = os.environ.get(args.key_env, "")
        if not key:
            print(f"错误: 环境变量 {args.key_env} 未设置；只汇总成本请加 --no-judge", file=sys.stderr)
            return EXIT_INPUT
        gw = Gateway(args.gateway, key)

    cases: list[Case] = []
    details: list[dict[str, Any]] = []
    if gw is None:
        for r in usable:
            case, detail = evaluate(None, r, args.judge_model)
            cases.append(case)
            details.append(detail)
    else:
        workers = max(1, args.concurrency)
        with ThreadPoolExecutor(max_workers=workers) as pool:
            for case, detail in pool.map(lambda r: evaluate(gw, r, args.judge_model), usable):
                cases.append(case)
                details.append(detail)

    summary = gwjudge.summarize(cases)
    notes = [
        f"日志 {args.log}：共 {len(records)} 条，状态分布 {status_count}；"
        f"其中可评审（两侧成功且留存原文）{len(usable)} 条。",
    ]
    if gw is None:
        notes.append("未调用评审模型（--no-judge）：质量保持率不可用，仅成本与用量有效。")
    report = gwjudge.format_report(summary, "影子流量质量报表", notes)

    if args.output:
        try:
            gwjudge.write_jsonl(args.output, details)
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
