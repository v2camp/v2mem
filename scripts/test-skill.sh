#!/usr/bin/env bash
# v2mem Skill contract check: one skill, one mem tool, no second runtime.
set -euo pipefail
root="$(cd "$(dirname "$0")/.." && pwd)"
skill="$root/skills/mem/SKILL.md"
test -f "$skill" || { echo "missing skills/mem/SKILL.md" >&2; exit 1; }
grep -q '^name: mem$' "$skill" || { echo "skill name must be mem" >&2; exit 1; }
for word in 记忆 mem-chat 淘汰区 规则 回放 更新; do
	grep -q "$word" "$skill" || { echo "missing trigger: $word" >&2; exit 1; }
done
for action in closeout search eviction rules_propose rules_apply replay memory_apply status; do
	grep -q "$action" "$skill" || { echo "missing action: $action" >&2; exit 1; }
done
if grep -q 'search/add/ls/touch' "$skill"; then
	echo "legacy multi-tool surface leaked into skill" >&2
	exit 1
fi
echo "skill test: PASS"
