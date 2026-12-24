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
import { useMutation } from '@tanstack/react-query'
import { useTranslation } from 'react-i18next'
import { toast } from 'sonner'
import { Button } from '@/components/ui/button'
import {
  Dialog,
  DialogContent,
  DialogDescription,
  DialogHeader,
  DialogTitle,
  DialogFooter,
} from '@/components/ui/dialog'
import { FieldGroup, Field, FieldLabel } from '@/components/ui/field'
import { Input } from '@/components/ui/input'
import {
  checkVerificationMethods,
  SecureVerificationDialog,
  type VerificationMethod,
  type VerificationMethods,
} from '@/features/auth/secure-verification'
import { recheckImageHold, type ImageHold } from '../../image-holds-api'

type Props = { task: ImageHold; onClose: () => void; onChecked: () => void }

export function ImageHoldDialog(props: Props) {
  const { t } = useTranslation()
  const [reason, setReason] = useState('')
  const [code, setCode] = useState('')
  const [method, setMethod] = useState<VerificationMethod>('2fa')
  const [methods, setMethods] = useState<VerificationMethods>()
  const task = props.task
  const check = useMutation({
    mutationFn: checkVerificationMethods,
    onSuccess: (result) => {
      if (!result.has2FA && !(result.hasPasskey && result.passkeySupported)) {
        toast.error(
          t(
            'Please enable Two-factor Authentication or Passkey before proceeding'
          )
        )
        return
      }
      setMethods(result)
      setMethod(result.has2FA ? '2fa' : 'passkey')
    },
  })
  const recheck = useMutation({
    // Neither the one-time code nor the proof is placed in mutation variables.
    mutationFn: () => recheckImageHold(task, reason, method, code),
    retry: false,
    gcTime: 0,
    onSuccess: (result) => {
      const message = ['SUCCESS', 'FAILURE'].includes(result.status)
        ? result.status
        : t('Result still unknown. The hold remains in place.')
      toast.info(message, {
        description: t('Audit ID') + ' ' + result.audit_id,
      })
      props.onChecked()
      props.onClose()
    },
    onError: (error) => {
      toast.error(error.message || t('Verification failed'))
      setCode('')
      props.onChecked()
    },
  })
  function cancelVerification() {
    if (recheck.isPending) return
    setMethods(undefined)
    setCode('')
  }
  const warning = t(
    'A verified result can trigger settlement or refund. Unknown results keep the hold.'
  )
  if (methods)
    return (
      <SecureVerificationDialog
        open
        methods={methods}
        state={{
          method,
          code,
          loading: recheck.isPending,
          title: t('Confirm upstream recheck'),
          description: task.task_id + ' · ' + reason.trim() + ' — ' + warning,
        }}
        onOpenChange={(open) => {
          if (!open) cancelVerification()
        }}
        onCancel={cancelVerification}
        onVerify={() => {
          if (!recheck.isPending) recheck.mutate()
        }}
        onCodeChange={setCode}
        onMethodChange={(value) => {
          setMethod(value)
          setCode('')
        }}
      />
    )
  return (
    <Dialog
      open
      onOpenChange={(open) => {
        if (!open) props.onClose()
      }}
    >
      <DialogContent className='max-h-[90dvh] overflow-y-auto sm:max-w-lg'>
        <DialogHeader>
          <DialogTitle>{t('Recheck upstream')}</DialogTitle>
          <DialogDescription>{warning}</DialogDescription>
        </DialogHeader>
        <dl className='grid grid-cols-[auto_minmax(0,1fr)] gap-x-4 gap-y-2'>
          {[
            [t('Task ID'), task.task_id],
            [t('Upstream Task ID'), task.upstream_task_id],
            [t('User ID'), task.user_id],
            [t('Channel ID'), task.channel_id],
            [
              t('Held quota'),
              task.quota.toLocaleString() + ' · ' + task.funding_source,
            ],
            [t('Reason'), task.reason],
          ].map(([label, value]) => (
            <div key={label} className='contents'>
              <dt className='text-muted-foreground'>{label}</dt>
              <dd className='break-all'>{value || '—'}</dd>
            </div>
          ))}
        </dl>
        <FieldGroup>
          <Field>
            <FieldLabel htmlFor='hold-reason'>
              {t('Reason for recheck')}
            </FieldLabel>
            <Input
              id='hold-reason'
              autoComplete='off'
              value={reason}
              onChange={(e) => setReason(e.target.value)}
              maxLength={256}
              required
            />
          </Field>
        </FieldGroup>
        <DialogFooter>
          <Button variant='outline' onClick={props.onClose}>
            {t('Cancel')}
          </Button>
          <Button
            disabled={
              !reason.trim() || /\p{Cc}/u.test(reason.trim()) || check.isPending
            }
            onClick={() => check.mutate()}
          >
            {t('Confirm upstream recheck')}
          </Button>
        </DialogFooter>
      </DialogContent>
    </Dialog>
  )
}
