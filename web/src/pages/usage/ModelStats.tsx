// SPDX-FileCopyrightText: 2026 yreidev 与贡献者（见 NOTICE）
// SPDX-License-Identifier: AGPL-3.0-only
// 复制或改写本文件须保留以上声明，并按 NOTICE 的署名条款注明出处：https://github.com/linguo2625469/workbuddy2api-panel

// 模型统计：按纯模型（不按积分倍率拆行）汇总 Token（含思考/缓存）、平均吐字速度、缓存命中率、
// 消耗积分与积分换算。数据全部来自 by_model（usage.Agg），请求数含失败尝试，
// 积分与换算只统计上游返回 usage.credit 的样本；思考 token 自升级后新请求才开始累计。
import { useMemo, useState, type ReactNode } from 'react'
import { Table, type SortDescriptor } from '@heroui/react'
import { fmtCredit, fmtK, fmtRate, fmtTok } from '../../lib/format'
import { cacheLevel, cacheRate, cacheRateText } from '../../lib/requests'
import { creditExchangeText } from '../../lib/usage'
import type { KeyedUsage, UsageResp } from '../../lib/types'
import { Empty } from '../../components/Feedback'
import { Panel } from '../../components/Panel'

const LEVEL_TEXT = { ok: 'text-success', warn: 'text-warning', error: 'text-danger' } as const

type Col = { id: string; label: string; val: (r: KeyedUsage) => number; fmt: (r: KeyedUsage) => ReactNode }

const cols = (maxTotal: number): Col[] => [
  {
    id: 'total_tokens', label: 'Token', val: (r) => r.total_tokens,
    fmt: (r) => {
      const width = maxTotal > 0 ? r.total_tokens / maxTotal * 100 : 0
      return (
        <span className="inline-flex w-40 flex-col items-end gap-1">
          <span>{fmtTok(r.total_tokens)}</span>
          <span className="h-2 w-full overflow-hidden rounded-full bg-surface-secondary" aria-hidden="true">
            <span className="block h-full rounded-full bg-purple-500" style={{ width: Math.max(0, Math.min(100, width)) + '%' }} />
          </span>
          <span className="whitespace-nowrap text-xs font-normal text-muted">思考 {fmtK(r.reasoning_tokens)} · 缓存 {fmtTok(r.cache_hit_tokens)}</span>
        </span>
      )
    },
  },
  { id: 'avg_tokens_per_second', label: '平均速度', val: (r) => r.avg_tokens_per_second || -1, fmt: (r) => fmtRate(r.avg_tokens_per_second) },
  {
    id: 'cache', label: '缓存命中', val: (r) => cacheRate(r.cache_hit_tokens, r.cache_miss_tokens) ?? -1,
    fmt: (r) => {
      const rate = cacheRate(r.cache_hit_tokens, r.cache_miss_tokens)
      return <span className={rate == null ? 'text-muted' : LEVEL_TEXT[cacheLevel(rate)]}>{cacheRateText(r.cache_hit_tokens, r.cache_miss_tokens)}</span>
    },
  },
  { id: 'credits', label: '消耗积分', val: (r) => r.credits || 0, fmt: (r) => fmtCredit(r.credits) },
  {
    id: 'ratio', label: '积分换算', val: (r) => (r.credit_samples && r.credit_tokens ? r.credits_per_1m_tokens || 0 : -1),
    fmt: (r) => {
      const t = creditExchangeText(r.credits_per_1m_tokens, r.credit_tokens, r.credit_samples)
      return (
        <span className="inline-flex flex-col text-left">
          <span>{t.main}</span>
          <span className="whitespace-nowrap text-xs text-muted">{t.sub}</span>
        </span>
      )
    },
  },
]

export function ModelStats({ data }: { data: UsageResp }) {
  const rows = useMemo(() => data.by_model || [], [data.by_model])
  const maxTotal = useMemo(() => rows.reduce((m, r) => Math.max(m, r.total_tokens || 0), 0), [rows])
  const colDefs = useMemo(() => cols(maxTotal), [maxTotal])
  const [sort, setSort] = useState<SortDescriptor>({ column: 'total_tokens', direction: 'descending' })
  const sorted = useMemo(() => {
    if (sort.column === 'key') {
      const out = [...rows].sort((a, b) => a.key.localeCompare(b.key))
      return sort.direction === 'descending' ? out.reverse() : out
    }
    const col = colDefs.find((c) => c.id === sort.column)
    if (!col) return rows
    const out = [...rows].sort((a, b) => col.val(a) - col.val(b))
    return sort.direction === 'descending' ? out.reverse() : out
  }, [rows, colDefs, sort])

  return (
    <Panel
      title="模型统计"
      desc={`${rows.length} 个模型 · 请求数含失败尝试，积分与换算只算上游返回积分的请求 · 思考 token 自升级后新请求起累计`}
      contentClassName="flex flex-col gap-4"
    >
      {!rows.length ? <Empty title="暂无数据">所选时间范围内还没有模型用量。</Empty> : (
        <Table variant="secondary">
          <Table.ScrollContainer>
            <Table.Content aria-label="模型统计" className="min-w-[860px]" sortDescriptor={sort} onSortChange={setSort}>
              <Table.Header>
                <Table.Column id="key" isRowHeader allowsSorting>
                  {({ sortDirection }) => <Table.SortableColumnHeader sortDirection={sortDirection}>模型</Table.SortableColumnHeader>}
                </Table.Column>
                {colDefs.map((c) => (
                  <Table.Column key={c.id} id={c.id} allowsSorting className={c.id === 'ratio' ? 'text-left' : 'text-right'}>
                    {({ sortDirection }) => (
                      <Table.SortableColumnHeader sortDirection={sortDirection} className={c.id === 'ratio' ? 'justify-start gap-1' : 'justify-end gap-1'}>{c.label}</Table.SortableColumnHeader>
                    )}
                  </Table.Column>
                ))}
              </Table.Header>
              <Table.Body>
                {sorted.map((r) => (
                  <Table.Row key={r.key} id={r.key}>
                    <Table.Cell>
                      <div className="flex flex-col">
                        <span className="break-all font-medium">{r.key || '—'}</span>
                        <span className="text-xs text-muted">{(r.requests || 0).toLocaleString()} 次请求</span>
                      </div>
                    </Table.Cell>
                    {colDefs.map((c) => (
                      <Table.Cell key={c.id} className={c.id === 'ratio' ? 'text-left font-mono text-sm tabular-nums' : 'text-right font-mono tabular-nums'}>
                        {c.fmt(r)}
                      </Table.Cell>
                    ))}
                  </Table.Row>
                ))}
              </Table.Body>
            </Table.Content>
          </Table.ScrollContainer>
        </Table>
      )}
    </Panel>
  )
}
