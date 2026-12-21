/*
Copyright (C) 2023-2026 QuantumNous

This program is free software: you can redistribute it and/or modify
it under the terms of the GNU Affero General Public License as
published by the Free Software Foundation, either version 3 of the
License, or (at your option) any later version.

This program is distributed in the hope that it will be useful,
but WITHOUT ANY WARRANTY; without even the implied warranty of
MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE. See the
GNU Affero General Public License for more details.

You should have received a copy of the GNU Affero General Public License
along with this program. If not, see <https://www.gnu.org/licenses/>.

For commercial licensing, please contact support@quantumnous.com
*/
import { useQuery } from '@tanstack/react-query'
import { getRouteApi } from '@tanstack/react-router'
import { useTranslation } from 'react-i18next'
import { formatLogQuota } from '@/lib/format'
import { cn } from '@/lib/utils'
import { useIsAdmin, useIsRoot } from '@/hooks/use-admin'
import { Skeleton } from '@/components/ui/skeleton'
import { getLogStats, getUserLogStats } from '../api'
import {
  logStatFilters,
  usageLogsManualRefreshQueryOptions,
} from '../lib/query-options'
import { buildApiParams } from '../lib/utils'
import { useUsageLogsContext } from './usage-logs-provider'

const route = getRouteApi('/_authenticated/usage-logs/$section')

function StatBadge(props: {
  label: string
  value: string | number
  accent: string
}) {
  return (
    <span className='border-border/60 bg-muted/25 inline-flex h-7 items-center gap-2 rounded-md border px-2.5 text-xs shadow-xs'>
      <span className={cn('h-3.5 w-0.5 rounded-full', props.accent)} />
      <span className='text-muted-foreground'>{props.label}</span>
      <span className='text-foreground/85 font-mono font-semibold tabular-nums'>
        {props.value}
      </span>
    </span>
  )
}

export function CommonLogsStats() {
  const { t } = useTranslation()
  const isAdmin = useIsAdmin()
  const isRoot = useIsRoot()
  const searchParams = route.useSearch()
  const { sensitiveVisible } = useUsageLogsContext()

  const { data: stats, isLoading } = useQuery({
    ...usageLogsManualRefreshQueryOptions,
    queryKey: [
      'usage-logs-stats',
      isAdmin,
      isRoot,
      logStatFilters(searchParams),
    ],
    retry: false,
    queryFn: async ({ signal }) => {
      const params = buildApiParams({
        page: 1,
        pageSize: 1,
        searchParams,
        columnFilters: [],
        isAdmin,
      })

      delete params.p
      delete params.page_size
      const result = isAdmin
        ? await getLogStats(params, signal)
        : await getUserLogStats(params, signal)

      return result.success && result.data ? result.data : null
    },
  })

  const profitAccent =
    (stats?.profit_quota || 0) < 0
      ? 'bg-red-500/70'
      : (stats?.profit_quota || 0) > 0
        ? 'bg-emerald-500/70'
        : 'bg-slate-400/70'

  if (isLoading) {
    return (
      <div className='flex items-center gap-2'>
        <Skeleton className='h-7 w-[150px] rounded-md' />
        <Skeleton className='h-7 w-[100px] rounded-md' />
        <Skeleton className='h-7 w-[120px] rounded-md' />
        {isRoot && <Skeleton className='h-7 w-[140px] rounded-md' />}
        {isRoot && <Skeleton className='h-7 w-[140px] rounded-md' />}
      </div>
    )
  }

  if (!stats) return <span>{t('Failed to load logs')}</span>

  return (
    <div className='flex flex-wrap items-center gap-2'>
      <StatBadge
        label={t('Usage')}
        value={sensitiveVisible ? formatLogQuota(stats?.quota || 0) : '••••'}
        accent='bg-sky-500/70'
      />
      {isRoot && (
        <StatBadge
          label={t('Cost')}
          value={
            sensitiveVisible ? formatLogQuota(stats?.cost_quota || 0) : '••••'
          }
          accent='bg-amber-500/70'
        />
      )}
      {isRoot && (
        <StatBadge
          label={t('Profit')}
          value={
            sensitiveVisible ? formatLogQuota(stats?.profit_quota || 0) : '••••'
          }
          accent={profitAccent}
        />
      )}
      <StatBadge
        label={t('RPM')}
        value={stats?.rpm || 0}
        accent='bg-rose-500/65'
      />
      <StatBadge
        label={t('TPM')}
        value={stats?.tpm || 0}
        accent='bg-slate-400/70'
      />
    </div>
  )
}
