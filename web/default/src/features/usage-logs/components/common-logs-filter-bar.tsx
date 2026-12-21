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
import { useState, useCallback } from 'react'
import { useQueryClient, useIsFetching } from '@tanstack/react-query'
import { useNavigate, getRouteApi } from '@tanstack/react-router'
import { type Table } from '@tanstack/react-table'
import { Eye, EyeOff } from 'lucide-react'
import { useTranslation } from 'react-i18next'
import { cn } from '@/lib/utils'
import { useIsAdmin, useIsRoot } from '@/hooks/use-admin'
import { Button } from '@/components/ui/button'
import { Input } from '@/components/ui/input'
import {
  Select,
  SelectContent,
  SelectGroup,
  SelectItem,
  SelectTrigger,
  SelectValue,
} from '@/components/ui/select'
import {
  Tooltip,
  TooltipContent,
  TooltipTrigger,
} from '@/components/ui/tooltip'
import { DataTableToolbar } from '@/components/data-table'
import { FilterCombobox } from '@/components/filter-combobox'
import {
  ALL_TOKEN_FILTER_VALUE,
  ALL_WORKSPACE_FILTER_VALUE,
  useWorkspaceTokenOptions,
} from '@/features/keys/hooks/use-workspace-token-options'
import { LOG_TYPES } from '../constants'
import { useLogFilterOptions } from '../hooks/use-log-filter-options'
import { buildSearchParams } from '../lib/filter'
import { logStatRefetchType } from '../lib/query-options'
import { getDefaultTimeRange } from '../lib/utils'
import type { CommonLogFilters } from '../types'
import { CommonLogsStats } from './common-logs-stats'
import { CompactDateTimeRangePicker } from './compact-date-time-range-picker'
import { useUsageLogsContext } from './usage-logs-provider'

const route = getRouteApi('/_authenticated/usage-logs/$section')
const logTypeValues = ['0', '1', '2', '3', '4', '5', '6', '7'] as const
const ALL_GROUP_FILTER_VALUE = '__all_groups__'
const ALL_CHANNEL_FILTER_VALUE = '__all_channels__'

type LogTypeValue = (typeof logTypeValues)[number]

function isLogTypeValue(value: string): value is LogTypeValue {
  return (logTypeValues as readonly string[]).includes(value)
}

interface CommonLogsFilterBarProps<TData> {
  table: Table<TData>
}

export function CommonLogsFilterBar<TData>(
  props: CommonLogsFilterBarProps<TData>
) {
  const { t } = useTranslation()
  const navigate = useNavigate()
  const queryClient = useQueryClient()
  const searchParams = route.useSearch()
  const isAdmin = useIsAdmin()
  const isRoot = useIsRoot()
  const {
    sensitiveVisible,
    setSensitiveVisible,
    profitVisible,
    setProfitVisible,
  } = useUsageLogsContext()
  const fetchingLogs = useIsFetching({ queryKey: ['logs'] })

  const readFilters = (): CommonLogFilters => {
    const { start, end } = getDefaultTimeRange()
    return {
      startTime: searchParams.startTime
        ? new Date(searchParams.startTime)
        : start,
      endTime: searchParams.endTime ? new Date(searchParams.endTime) : end,
      channel: searchParams.channel,
      model: searchParams.model,
      token: searchParams.token,
      workspace: searchParams.workspace,
      group: searchParams.group,
      username: searchParams.username,
      requestId: searchParams.requestId,
      upstreamRequestId: searchParams.upstreamRequestId,
    }
  }
  const appliedType =
    searchParams.type?.length === 1 ? searchParams.type[0] : ''
  const [filters, setFilters] = useState(readFilters)
  const [logType, setLogType] = useState<LogTypeValue | ''>(appliedType)
  const [applied, setApplied] = useState(searchParams)
  // Replace the whole draft on navigation so a cleared request ID cannot
  // survive a reset or browser history change. Keep drafts when paging.
  if (logStatRefetchType(applied, searchParams) === 'none') {
    setApplied(searchParams)
    setFilters(readFilters())
    setLogType(appliedType)
  }

  const handleChange = useCallback(
    (field: keyof CommonLogFilters, value: Date | string | undefined) => {
      setFilters((prev) => ({ ...prev, [field]: value }))
    },
    []
  )

  const applySearch = useCallback(
    (search: Record<string, unknown>) => {
      const refetchType = logStatRefetchType(searchParams, search)
      void queryClient.invalidateQueries(
        { queryKey: ['usage-logs-stats'], refetchType },
        { cancelRefetch: false }
      )
      void queryClient.invalidateQueries({ queryKey: ['logs'], refetchType })
      void navigate({
        to: '/usage-logs/$section',
        params: { section: 'common' },
        search,
      })
    },
    [navigate, queryClient, searchParams]
  )

  const handleApply = useCallback(() => {
    applySearch({
      ...buildSearchParams(filters, 'common'),
      ...(logType ? { type: [logType] } : {}),
      page: 1,
    })
  }, [filters, logType, applySearch])

  const handleReset = useCallback(() => {
    const { start, end } = getDefaultTimeRange()
    setFilters({ startTime: start, endTime: end })
    setLogType('')
    applySearch({ page: 1, startTime: start.getTime(), endTime: end.getTime() })
  }, [applySearch])

  const handleKeyDown = useCallback(
    (e: React.KeyboardEvent) => {
      if (e.key === 'Enter') handleApply()
    },
    [handleApply]
  )

  const hasExpandedFilters =
    !!filters.token ||
    !!filters.workspace ||
    !!filters.username ||
    !!filters.channel ||
    !!filters.requestId ||
    !!filters.upstreamRequestId

  const hasAdditionalFilters =
    !!filters.model || !!filters.group || !!logType || hasExpandedFilters

  const inputClass = 'w-full sm:w-[140px] lg:w-[160px]'
  const sensitiveInputClass = sensitiveVisible
    ? undefined
    : '[-webkit-text-security:disc]'
  const { workspaceOptions, tokenOptions } = useWorkspaceTokenOptions({
    workspaceName: filters.workspace,
    tokenName: filters.token,
  })
  const { groupOptions, channelOptions } = useLogFilterOptions({
    group: filters.group,
    channel: filters.channel,
    includeChannels: isAdmin,
  })

  const statsBar = (
    <div className='flex flex-wrap items-center gap-2'>
      <CommonLogsStats />
      <Tooltip>
        <TooltipTrigger
          render={
            <Button
              variant='ghost'
              size='icon'
              onClick={() => setSensitiveVisible(!sensitiveVisible)}
              aria-label={sensitiveVisible ? t('Hide') : t('Show')}
              className='text-muted-foreground hover:text-foreground size-7'
            />
          }
        >
          {sensitiveVisible ? <Eye /> : <EyeOff />}
        </TooltipTrigger>
        <TooltipContent>
          {sensitiveVisible ? t('Hide') : t('Show')}
        </TooltipContent>
      </Tooltip>
    </div>
  )

  return (
    <DataTableToolbar
      table={props.table}
      leftActions={statsBar}
      additionalViewOptions={
        isRoot
          ? [
              {
                id: 'profit',
                label: t('Profit'),
                checked: profitVisible,
                onCheckedChange: setProfitVisible,
              },
            ]
          : undefined
      }
      customSearch={
        <CompactDateTimeRangePicker
          start={filters.startTime}
          end={filters.endTime}
          onChange={({ start, end }) => {
            handleChange('startTime', start)
            handleChange('endTime', end)
          }}
          className='w-full sm:w-[340px]'
        />
      }
      additionalSearch={
        <>
          <Input
            placeholder={t('Model Name')}
            autoComplete='off'
            value={filters.model || ''}
            onChange={(e) => handleChange('model', e.target.value)}
            onKeyDown={handleKeyDown}
            className={inputClass}
          />
          <FilterCombobox
            options={groupOptions}
            value={filters.group}
            allValue={ALL_GROUP_FILTER_VALUE}
            allLabel={t('All Groups')}
            placeholder={t('Group')}
            onValueChange={(value) => handleChange('group', value)}
            className={inputClass}
          />
          <Select
            items={[
              { value: 'all', label: t('All Types') },
              ...LOG_TYPES.map((type) => ({
                value: String(type.value),
                label: t(type.label),
              })),
            ]}
            value={logType}
            onValueChange={(value) => {
              setLogType(value !== null && isLogTypeValue(value) ? value : '')
            }}
          >
            <SelectTrigger className={inputClass}>
              <SelectValue placeholder={t('All Types')} />
            </SelectTrigger>
            <SelectContent alignItemWithTrigger={false}>
              <SelectGroup>
                <SelectItem value='all'>{t('All Types')}</SelectItem>
                {LOG_TYPES.map((type) => (
                  <SelectItem key={type.value} value={String(type.value)}>
                    {t(type.label)}
                  </SelectItem>
                ))}
              </SelectGroup>
            </SelectContent>
          </Select>
        </>
      }
      expandable={
        <>
          <FilterCombobox
            options={workspaceOptions}
            value={filters.workspace}
            allValue={ALL_WORKSPACE_FILTER_VALUE}
            allLabel={t('All Workspaces')}
            placeholder={t('Workspace Name')}
            onValueChange={(value) => {
              handleChange('workspace', value)
              if (value !== filters.workspace) handleChange('token', undefined)
            }}
            className={inputClass}
          />
          <FilterCombobox
            options={tokenOptions}
            value={filters.token}
            allValue={ALL_TOKEN_FILTER_VALUE}
            allLabel={t('All Tokens')}
            placeholder={t('Token Name')}
            onValueChange={(value) => handleChange('token', value)}
            className={inputClass}
          />
          {isAdmin && (
            <Input
              placeholder={t('Username')}
              autoComplete='off'
              value={filters.username || ''}
              onChange={(e) => handleChange('username', e.target.value)}
              onKeyDown={handleKeyDown}
              className={cn(inputClass, sensitiveInputClass)}
            />
          )}
          {isAdmin && (
            <FilterCombobox
              options={channelOptions}
              value={filters.channel}
              allValue={ALL_CHANNEL_FILTER_VALUE}
              allLabel={t('All Channels')}
              placeholder={t('Channel ID')}
              onValueChange={(value) => handleChange('channel', value)}
              className={inputClass}
            />
          )}
          <Input
            placeholder={t('Request ID')}
            autoComplete='off'
            value={filters.requestId || ''}
            onChange={(e) => handleChange('requestId', e.target.value)}
            onKeyDown={handleKeyDown}
            className={inputClass}
          />
          <Input
            placeholder={t('Upstream Request ID')}
            autoComplete='off'
            value={filters.upstreamRequestId || ''}
            onChange={(e) => handleChange('upstreamRequestId', e.target.value)}
            onKeyDown={handleKeyDown}
            className={inputClass}
          />
        </>
      }
      hasExpandedActiveFilters={hasExpandedFilters}
      hasAdditionalFilters={hasAdditionalFilters}
      onSearch={handleApply}
      searchLoading={fetchingLogs > 0}
      onReset={handleReset}
    />
  )
}
