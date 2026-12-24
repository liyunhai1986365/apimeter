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
import React, { useState } from 'react';
import { Input, Modal, Typography } from '@douyinfe/semi-ui';
import { useTranslation } from 'react-i18next';
import { API, showError, showInfo } from '../../../../helpers';
import {
  buildAssertionResult,
  prepareCredentialRequestOptions,
} from '../../../../helpers/passkey';
import { SecureVerificationService } from '../../../../services/secureVerification';
import SecureVerificationModal from '../../../common/modals/SecureVerificationModal';

const scope = 'image.hold.recheck';

async function verifyHold(method, code) {
  if (method === '2fa')
    return (
      await API.post('/api/verify', { method, scope, code: code?.trim() })
    ).data;
  const { data } = await API.post('/api/user/passkey/verify/begin', { scope });
  if (!data?.success || !data.data?.flow_token) throw new Error(data?.message);
  const publicKey = prepareCredentialRequestOptions(data.data.options);
  const credential = await navigator.credentials.get({ publicKey });
  if (!credential) throw new Error();
  return (
    await API.post('/api/user/passkey/verify/finish', {
      flow_token: data.data.flow_token,
      credential: buildAssertionResult(credential),
    })
  ).data;
}

export default function ImageHoldModal({ task, onClose, onChecked }) {
  const { t } = useTranslation();
  const [reason, setReason] = useState('');
  const [loading, setLoading] = useState(false);
  const [code, setCode] = useState('');
  const [method, setMethod] = useState('2fa');
  const [methods, setMethods] = useState(null);
  const warning = t('可信终态会触发正常结算或退款。结果未知时继续保留预扣。');
  const ready = !!reason.trim() && !/\p{Cc}/u.test(reason.trim());
  async function confirm() {
    if (!ready || loading) return;
    setLoading(true);
    const result =
      await SecureVerificationService.checkAvailableVerificationMethods();
    setLoading(false);
    if (!result.has2FA && !(result.hasPasskey && result.passkeySupported)) {
      showError(t('您需要先启用两步验证或 Passkey 才能执行此操作'));
      return;
    }
    setMethods(result);
    setMethod(result.has2FA ? '2fa' : 'passkey');
  }
  async function recheck() {
    if (loading || !ready) return;
    setLoading(true);
    try {
      const proof = await verifyHold(method, code);
      if (
        !proof?.success ||
        !proof.data?.proof_token ||
        proof.data.scope !== scope ||
        proof.data.method !== method
      )
        throw new Error(proof?.message);
      const { data } = await API.post(
        '/api/task/image-holds/' + task.id + '/recheck',
        { task_id: task.task_id, reason: reason.trim(), confirmed: true },
        { headers: { 'X-Security-Proof': proof.data.proof_token } },
      );
      if (!data?.success || !data.data?.audit_id)
        throw new Error(data?.message);
      const outcome = ['SUCCESS', 'FAILURE'].includes(data.data.status)
        ? data.data.status
        : t('结果仍未知，预扣继续保留。');
      showInfo(outcome + ' · ' + t('审计 ID') + ' ' + data.data.audit_id);
      onClose();
    } catch (error) {
      showError(error.message || t('验证失败'));
      setCode('');
    } finally {
      setLoading(false);
      onChecked();
    }
  }
  if (methods)
    return (
      <SecureVerificationModal
        visible
        verificationMethods={methods}
        verificationState={{ method, code, loading }}
        onVerify={recheck}
        onCancel={() => {
          if (!loading) {
            setMethods(null);
            setCode('');
          }
        }}
        onCodeChange={setCode}
        onMethodSwitch={(value) => {
          setMethod(value);
          setCode('');
        }}
        title={t('确认重新核查')}
        description={task.task_id + ' · ' + reason.trim() + ' — ' + warning}
      />
    );
  return (
    <Modal
      visible
      title={t('重新查询上游')}
      okText={t('确认重新核查')}
      onCancel={onClose}
      onOk={confirm}
      okButtonProps={{ disabled: !ready }}
      confirmLoading={loading}
      width={500}
      style={{ maxWidth: '92vw' }}
    >
      <Typography.Paragraph type='secondary'>{warning}</Typography.Paragraph>
      <dl className='my-4 grid grid-cols-[auto_minmax(0,1fr)] gap-x-4 gap-y-2'>
        {[
          [t('任务 ID'), task.task_id],
          [t('上游任务 ID'), task.upstream_task_id],
          [t('用户 ID'), task.user_id],
          [t('渠道 ID'), task.channel_id],
          [
            t('预扣额度'),
            task.quota.toLocaleString() + ' · ' + task.funding_source,
          ],
          [t('原因'), task.reason],
        ].map(([label, value]) => (
          <React.Fragment key={label}>
            <dt>{label}</dt>
            <dd className='break-all'>{value || '—'}</dd>
          </React.Fragment>
        ))}
      </dl>
      <label htmlFor='hold-reason'>{t('核查原因')}</label>
      <Input
        id='hold-reason'
        autoComplete='off'
        value={reason}
        onChange={setReason}
        maxLength={256}
      />
    </Modal>
  );
}
