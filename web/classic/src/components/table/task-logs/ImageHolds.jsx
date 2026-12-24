/*
Copyright (C) 2025 QuantumNous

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
import React, { useEffect, useState } from 'react';
import { Button, Input, Table } from '@douyinfe/semi-ui';
import { useTranslation } from 'react-i18next';
import { API, isRoot, showError, timestamp2string } from '../../../helpers';
import ImageHoldModal from './modals/ImageHoldModal';

const pageSize = 20;
const timestamp = (value) => (value ? timestamp2string(value) : '—');

export default function ImageHolds({ refreshLogs }) {
  const { t } = useTranslation();
  const [query, setQuery] = useState({ page: 1, taskId: '' });
  const [filter, setFilter] = useState('');
  const [page, setPage] = useState(null);
  const [loading, setLoading] = useState(true);
  const [selected, setSelected] = useState(null);
  const root = isRoot();
  useEffect(() => {
    let active = true;
    setLoading(true);
    setPage(null);
    API.get('/api/task/image-holds', {
      params: {
        p: query.page,
        page_size: pageSize,
        task_id: query.taskId || undefined,
      },
      disableDuplicate: true,
    })
      .then(({ data }) => {
        if (!active) return;
        if (!data?.success || !data.data) throw new Error(data?.message);
        setPage({ ...data.data, fetched: Date.now() / 1000 });
      })
      .catch((error) => {
        if (active) showError(error.message || t('加载失败'));
      })
      .finally(() => {
        if (active) setLoading(false);
      });
    return () => {
      active = false;
    };
  }, [query, t]);

  const columns = [
    {
      title: t('任务 ID') + ' / ' + t('上游任务 ID'),
      width: 260,
      render: (_, row) => (
        <div className='break-all'>
          {row.task_id}
          <div className='text-xs'>{row.upstream_task_id || '—'}</div>
        </div>
      ),
    },
    {
      title: t('用户 ID') + ' / ' + t('渠道 ID'),
      width: 145,
      render: (_, row) => row.user_id + ' / ' + row.channel_id,
    },
    {
      title: t('预扣额度'),
      width: 120,
      render: (_, row) => (
        <>
          {row.quota.toLocaleString()}
          <div className='text-xs'>{row.funding_source}</div>
        </>
      ),
    },
    {
      title: t('提交时间') + ' / ' + t('最近核查时间'),
      width: 208,
      render: (_, row) => (
        <>
          {timestamp(row.submit_time)}
          <div className='text-xs'>{timestamp(row.last_checked_at)}</div>
        </>
      ),
    },
    {
      title: t('状态') + ' / ' + t('原因'),
      width: 215,
      render: (_, row) => (
        <div className='break-all'>
          {row.status}
          <div className='text-xs'>{row.reason || '—'}</div>
        </div>
      ),
    },
  ];
  if (root)
    columns.push({
      title: t('操作'),
      width: 125,
      render: (_, row) => (
        <Button
          size='small'
          disabled={loading}
          onClick={() => setSelected(row)}
        >
          {t('重新查询上游')}
        </Button>
      ),
    });
  const search = () => setQuery({ page: 1, taskId: filter.trim() });
  return (
    <div className='flex min-w-0 flex-col gap-4'>
      <div className='flex flex-wrap items-center gap-2'>
        <Input
          aria-label={t('任务 ID')}
          placeholder={t('任务 ID')}
          style={{ width: 260 }}
          value={filter}
          onChange={setFilter}
          onEnterPress={search}
        />
        <Button theme='solid' onClick={search} disabled={loading}>
          {t('搜索')}
        </Button>
        <Button
          onClick={() => {
            setFilter('');
            setQuery({ page: 1, taskId: '' });
          }}
        >
          {t('重置')}
        </Button>
        <Button onClick={() => setQuery({ ...query })} disabled={loading}>
          {t('刷新')}
        </Button>
      </div>
      {page && (
        <div role='status' className='flex flex-wrap gap-x-6 gap-y-2 text-sm'>
          <span>
            {t('图片超龄预扣')} <strong>{page.total}</strong>
          </span>
          <span>
            {t('预扣额度')} <strong>{page.total_quota.toLocaleString()}</strong>
          </span>
          {page.oldest_submit_time > 0 && (
            <span>
              {t('最长等待（分钟）')}{' '}
              <strong>
                {Math.max(
                  0,
                  Math.floor((page.fetched - page.oldest_submit_time) / 60),
                )}
              </strong>
            </span>
          )}
        </div>
      )}
      <Table
        size='small'
        rowKey='id'
        columns={columns}
        dataSource={page?.items || []}
        loading={loading}
        scroll={{ x: root ? 1073 : 948 }}
        pagination={{
          currentPage: query.page,
          pageSize,
          total: page?.total || 0,
          onPageChange: (p) => setQuery({ ...query, page: p }),
        }}
      />
      {root && selected && (
        <ImageHoldModal
          task={selected}
          onClose={() => setSelected(null)}
          onChecked={() => {
            setQuery({ ...query });
            refreshLogs();
          }}
        />
      )}
    </div>
  );
}
