import { useState } from 'react'
import { Controller, type UseFormReturn } from 'react-hook-form'
import { useMutation } from '@tanstack/react-query'
import { useTranslation } from 'react-i18next'
import { toast } from 'sonner'
import { Button } from '@/components/ui/button'
import {
  Field,
  FieldGroup,
  FieldLabel,
  FieldSet,
  FieldLegend,
  FieldDescription,
} from '@/components/ui/field'
import { Input } from '@/components/ui/input'
import {
  Select,
  SelectContent,
  SelectGroup,
  SelectItem,
  SelectTrigger,
  SelectValue,
} from '@/components/ui/select'
import { Switch } from '@/components/ui/switch'
import { migrateSandRead } from '../../api'
import type { ChannelFormValues } from '../../lib/channel-form'

const operations = {
  native_create: '/v2/generations',
  native_query: '/v2/generations/{id}',
  ark_create: '/compatible/ark/api/v3/contents/generations/tasks',
  ark_query: '/compatible/ark/api/v3/contents/generations/tasks/{id}',
  asset_upload: '/v1/assets',
  asset_query: '/v1/assets/{id}',
  asset_delete: '/v1/assets/{id}',
  batch_create: '/v2/batches',
  batch_query: '/v2/batches/{id}',
  batch_result: '/v2/batches/{id}/result',
}

export function SandFields({
  form,
  channelId,
}: {
  form: UseFormReturn<ChannelFormValues>
  channelId: number | null
}) {
  const { t } = useTranslation()
  const profile = form.watch('protocol_profile_id')
  const presets = [
    'sandai-official-magi-2',
    'sandai-official-magi-2-receipts',
    'sand-xinglang-v1',
  ]
  if (!presets.includes(profile || '')) return null

  return (
    <FieldGroup className='px-4 py-3'>
      <Field>
        <FieldLabel htmlFor='sand-account'>
          {t('Sand upstream account ID')}
        </FieldLabel>
        <Input id='sand-account' {...form.register('sand_account_id')} />
      </Field>
      <Controller
        control={form.control}
        name='sand_ark_enabled'
        render={({ field }) => (
          <Field orientation='horizontal'>
            <FieldLabel htmlFor='sand-ark'>
              {t('Enable Sand Ark operations')}
            </FieldLabel>
            <Switch
              id='sand-ark'
              checked={field.value ?? profile !== 'sand-xinglang-v1'}
              onCheckedChange={field.onChange}
            />
          </Field>
        )}
      />
      {Object.entries(operations).map(([operation, path]) => (
        <Field key={operation}>
          <FieldLabel htmlFor={'sand-' + operation}>{operation}</FieldLabel>
          <Input
            id={'sand-' + operation}
            placeholder={path}
            {...form.register(`sand_paths.${operation}`)}
          />
        </Field>
      ))}
      {channelId &&
        presets.includes(
          form.formState.defaultValues?.protocol_profile_id || ''
        ) && (
          <SandReadMigration
            key={channelId}
            channelId={channelId}
            unsaved={Object.keys(form.formState.dirtyFields).length > 0}
          />
        )}
    </FieldGroup>
  )
}

function SandReadMigration({
  channelId,
  unsaved,
}: {
  channelId: number
  unsaved: boolean
}) {
  const { t } = useTranslation()
  const [kind, setKind] = useState<'video' | 'asset' | 'batch'>('video')
  const [publicId, setPublicId] = useState('')
  const items = [
    { value: 'video', label: t('Video') },
    { value: 'asset', label: t('Media asset') },
    { value: 'batch', label: t('Offline batch') },
  ] as const
  const migration = useMutation({
    mutationFn: async () => {
      const result = await migrateSandRead(channelId, kind, publicId.trim())
      if (!result.success)
        throw new Error(result.message || t('Operation failed'))
    },
    onSuccess: () => {
      toast.success(t('Historical read address updated'))
      setPublicId('')
    },
    onError: (error) => toast.error(error.message || t('Operation failed')),
  })
  return (
    <FieldSet disabled={migration.isPending}>
      <FieldLegend>{t('Migrate a historical read address')}</FieldLegend>
      <FieldDescription>
        {t(
          'Save the new channel address and paths first. Then verify a public resource ID to move its reads.'
        )}
      </FieldDescription>
      <Field>
        <FieldLabel htmlFor='sand-read-kind'>{t('Resource type')}</FieldLabel>
        <Select
          value={kind}
          items={[...items]}
          onValueChange={(next) => {
            if (next) setKind(next)
          }}
        >
          <SelectTrigger id='sand-read-kind'>
            <SelectValue />
          </SelectTrigger>
          <SelectContent>
            <SelectGroup>
              {items.map((item) => (
                <SelectItem key={item.value} value={item.value}>
                  {item.label}
                </SelectItem>
              ))}
            </SelectGroup>
          </SelectContent>
        </Select>
      </Field>
      <Field>
        <FieldLabel htmlFor='sand-public-id'>
          {t('Public resource ID')}
        </FieldLabel>
        <Input
          id='sand-public-id'
          value={publicId}
          onChange={(event) => setPublicId(event.target.value)}
          onKeyDown={(event) => {
            if (event.key === 'Enter') event.preventDefault()
          }}
        />
      </Field>
      <Button
        type='button'
        variant='outline'
        disabled={unsaved || migration.isPending || !publicId.trim()}
        onClick={() => migration.mutate()}
      >
        {t('Verify and migrate')}
      </Button>
    </FieldSet>
  )
}
