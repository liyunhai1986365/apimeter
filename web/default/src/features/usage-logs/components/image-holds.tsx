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
import { useState } from 'react'
import { useQuery, useQueryClient } from '@tanstack/react-query'
import { useTranslation } from 'react-i18next'
import { useAuthStore } from '@/stores/auth-store'
import { formatTimestampToDate } from '@/lib/format'
import { useIsRoot } from '@/hooks/use-admin'
import { Button } from '@/components/ui/button'
import { Input } from '@/components/ui/input'
import {
  Table,
  TableBody,
  TableCell,
  TableHead,
  TableHeader,
  TableRow,
} from '@/components/ui/table'
import {
  holdPageSize,
  listImageHolds,
  type ImageHold,
} from '../image-holds-api'
import { ImageHoldDialog } from './dialogs/image-hold-dialog'

export function ImageHolds() {
  const { t } = useTranslation()
  const isRoot = useIsRoot()
  const viewer = useAuthStore((state) => state.viewerRevision)
  const [page, setPage] = useState(1)
  const [filter, setFilter] = useState('')
  const [taskID, setTaskID] = useState('')
  const [selected, setSelected] = useState<ImageHold>()
  const queryClient = useQueryClient()
  const { data, dataUpdatedAt, isFetching, isError, refetch } = useQuery({
    queryKey: ['image-holds', viewer, page, taskID],
    queryFn: ({ signal }) => listImageHolds(page, taskID, signal),
    retry: false,
    gcTime: 0,
  })
  function search(id: string) {
    setFilter(id)
    setPage(1)
    setTaskID(id.trim())
    if (page === 1 && taskID === id.trim()) void refetch()
  }
  return (
    <div className='flex min-w-0 flex-col gap-4'>
      <form
        className='flex flex-wrap items-center gap-2'
        onSubmit={(e) => {
          e.preventDefault()
          search(filter)
        }}
      >
        <Input
          aria-label={t('Task ID')}
          placeholder={t('Filter by task ID')}
          value={filter}
          onChange={(event) => setFilter(event.target.value)}
          className='sm:w-72'
        />
        <Button type='submit' disabled={isFetching}>
          {t('Search')}
        </Button>
        <Button type='button' variant='outline' onClick={() => search('')}>
          {t('Reset')}
        </Button>
        <Button
          type='button'
          variant='outline'
          onClick={() => void refetch()}
          disabled={isFetching}
        >
          {t('Refresh')}
        </Button>
      </form>
      <div
        role='status'
        className='flex flex-wrap items-center gap-x-6 gap-y-2 text-sm'
      >
        {isError && t('Could not load image holds')}
        {isFetching && t('Loading...')}
        {data && (
          <>
            <span>
              {t('Overdue image holds')} <strong>{data.total}</strong>
            </span>
            <span>
              {t('Held quota')}{' '}
              <strong>{data.total_quota.toLocaleString()}</strong>
            </span>
            {data.oldest_submit_time > 0 && (
              <span>
                {t('Longest wait (minutes)')}{' '}
                <strong>
                  {Math.max(
                    0,
                    Math.floor(
                      (dataUpdatedAt / 1000 - data.oldest_submit_time) / 60
                    )
                  )}
                </strong>
              </span>
            )}
          </>
        )}
      </div>
      <div className='rounded-lg border'>
        <Table>
          <TableHeader>
            <TableRow>
              <TableHead>
                {t('Task ID')} / {t('Upstream Task ID')}
              </TableHead>
              <TableHead>
                {t('User ID')} / {t('Channel ID')}
              </TableHead>
              <TableHead>{t('Held quota')}</TableHead>
              <TableHead>
                {t('Submit Time')} / {t('Last checked')}
              </TableHead>
              <TableHead>
                {t('Status')} / {t('Reason')}
              </TableHead>
              {isRoot && <TableHead>{t('Actions')}</TableHead>}
            </TableRow>
          </TableHeader>
          <TableBody>
            {data?.items?.map((task) => (
              <TableRow key={task.id}>
                <TableCell className='max-w-72 font-mono text-xs break-all whitespace-normal'>
                  {task.task_id}
                  <div className='text-muted-foreground'>
                    {task.upstream_task_id || '—'}
                  </div>
                </TableCell>
                <TableCell>
                  {task.user_id} / {task.channel_id}
                </TableCell>
                <TableCell>
                  {task.quota.toLocaleString()}
                  <div className='text-muted-foreground'>
                    {task.funding_source}
                  </div>
                </TableCell>
                <TableCell className='tabular-nums'>
                  {formatTimestampToDate(task.submit_time)}
                  <div className='text-muted-foreground'>
                    {task.last_checked_at > 0
                      ? formatTimestampToDate(task.last_checked_at)
                      : '—'}
                  </div>
                </TableCell>
                <TableCell className='max-w-64 whitespace-normal'>
                  {task.status}
                  <div className='text-muted-foreground break-words'>
                    {task.reason || '—'}
                  </div>
                </TableCell>
                {isRoot && (
                  <TableCell>
                    <Button
                      size='sm'
                      variant='outline'
                      disabled={isFetching || isError}
                      onClick={() => setSelected(task)}
                    >
                      {t('Recheck upstream')}
                    </Button>
                  </TableCell>
                )}
              </TableRow>
            ))}
            {!isFetching && !isError && !data?.items?.length && (
              <TableRow>
                <TableCell colSpan={isRoot ? 6 : 5} className='text-center'>
                  {t('No data')}
                </TableCell>
              </TableRow>
            )}
          </TableBody>
        </Table>
      </div>
      <div className='flex items-center justify-end gap-3'>
        <Button
          variant='outline'
          disabled={isFetching || page <= 1}
          onClick={() => setPage(page - 1)}
        >
          {t('Previous')}
        </Button>
        <span className='text-sm'>
          {page} /{' '}
          {Math.max(page, Math.ceil((data?.total ?? 0) / holdPageSize))}
        </span>
        <Button
          variant='outline'
          disabled={isFetching || page * holdPageSize >= (data?.total ?? 0)}
          onClick={() => setPage(page + 1)}
        >
          {t('Next')}
        </Button>
      </div>
      {isRoot && selected && (
        <ImageHoldDialog
          task={selected}
          onClose={() => setSelected(undefined)}
          onChecked={() => {
            void queryClient.invalidateQueries({ queryKey: ['logs', 'task'] })
            void refetch()
          }}
        />
      )}
    </div>
  )
}
