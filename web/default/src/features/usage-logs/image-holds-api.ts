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
import { api } from '@/lib/api'
import {
  buildAssertionResult,
  prepareCredentialRequestOptions,
} from '@/lib/passkey'
import type { VerificationMethod } from '@/features/auth/secure-verification'

export type ImageHold = {
  id: number
  task_id: string
  upstream_task_id: string
  user_id: number
  channel_id: number
  quota: number
  submit_time: number
  last_checked_at: number
  status: string
  reason: string
  funding_source: string
}

type HoldPage = {
  items: ImageHold[]
  total: number
  total_quota: number
  oldest_submit_time: number
}

const endpoint = '/api/task/image-holds'
const scope = 'image.hold.recheck'
export const holdPageSize = 20

export async function listImageHolds(
  page: number,
  taskID: string,
  signal: AbortSignal
): Promise<HoldPage> {
  const { data } = await api.get(endpoint, {
    params: { p: page, page_size: holdPageSize, task_id: taskID || undefined },
    signal,
  })
  if (!data?.success || !data.data) throw new Error(data?.message)
  return data.data
}

// Only this scoped proof is valid for an image hold. Keep it local to one POST.
async function verifyHold(method: VerificationMethod, code?: string) {
  if (method === '2fa') {
    return (
      await api.post('/api/verify', { method, scope, code: code?.trim() })
    ).data
  }
  const { data } = await api.post('/api/user/passkey/verify/begin', { scope })
  if (!data?.success || !data.data?.flow_token) throw new Error(data?.message)
  const publicKey = prepareCredentialRequestOptions(data.data.options)
  const credential = (await navigator.credentials.get({
    publicKey,
  })) as PublicKeyCredential | null
  if (!credential) throw new Error()
  return (
    await api.post('/api/user/passkey/verify/finish', {
      flow_token: data.data.flow_token,
      credential: buildAssertionResult(credential),
    })
  ).data
}

export async function recheckImageHold(
  task: ImageHold,
  reason: string,
  method: VerificationMethod,
  code?: string
): Promise<{ status: string; audit_id: string }> {
  const proof = await verifyHold(method, code)
  if (
    !proof?.success ||
    !proof.data?.proof_token ||
    proof.data.scope !== scope ||
    proof.data.method !== method
  ) {
    throw new Error(proof?.message)
  }
  const { data } = await api.post(
    endpoint + '/' + task.id + '/recheck',
    { task_id: task.task_id, reason: reason.trim(), confirmed: true },
    { headers: { 'X-Security-Proof': proof.data.proof_token } }
  )
  if (!data?.success || !data.data?.audit_id) throw new Error(data?.message)
  return data.data
}
