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
import { useId } from 'react'
import { useTranslation } from 'react-i18next'
import {
  Field,
  FieldDescription,
  FieldGroup,
  FieldLabel,
} from '@/components/ui/field'
import { Input } from '@/components/ui/input'
import { Switch } from '@/components/ui/switch'
import {
  Table,
  TableBody,
  TableCell,
  TableHead,
  TableHeader,
  TableRow,
} from '@/components/ui/table'
import { VIDEO_RESOLUTIONS } from '@/features/pricing/lib/video-usage-pricing'
import {
  editVideoRate,
  parseVideoRate,
  type VideoPricingDraft,
} from './video-pricing-draft'

export function VideoPricingFields(props: {
  draft: VideoPricingDraft
  onChange: (draft: VideoPricingDraft) => void
}) {
  const { t } = useTranslation()
  const id = useId()
  const draft = props.draft
  const columns: { side: 'input' | 'output'; label: string }[] = draft.samePrice
    ? [{ side: 'input', label: t('Price (USD/s)') }]
    : [
        { side: 'input', label: t('Input (USD/s)') },
        { side: 'output', label: t('Output (USD/s)') },
      ]

  return (
    <FieldGroup className='gap-3'>
      <Field orientation='horizontal'>
        <Switch
          id={id + '-shared'}
          checked={draft.samePrice}
          onCheckedChange={(samePrice) =>
            props.onChange({ ...draft, samePrice })
          }
        />
        <FieldLabel htmlFor={id + '-shared'}>
          {t('Same price for input and output')}
        </FieldLabel>
      </Field>
      <Table>
        <TableHeader>
          <TableRow>
            <TableHead scope='col'>{t('Video resolution')}</TableHead>
            {columns.map(({ side, label }) => (
              <TableHead key={side} scope='col' id={id + side}>
                {label}
              </TableHead>
            ))}
          </TableRow>
        </TableHeader>
        <TableBody>
          {VIDEO_RESOLUTIONS.map((resolution) => (
            <TableRow key={resolution}>
              <TableHead scope='row' id={id + resolution}>
                {resolution}
              </TableHead>
              {columns.map(({ side }) => {
                const value = draft.rates[resolution][side]
                const invalid = !!value && parseVideoRate(value) === null
                return (
                  <TableCell key={side}>
                    <Field data-invalid={invalid || undefined}>
                      <Input
                        required
                        inputMode='decimal'
                        aria-labelledby={[id + resolution, id + side].join(' ')}
                        aria-invalid={invalid || undefined}
                        aria-describedby={id + '-help'}
                        value={value}
                        onChange={(event) =>
                          props.onChange(
                            editVideoRate(
                              draft,
                              resolution,
                              side,
                              event.target.value
                            )
                          )
                        }
                      />
                    </Field>
                  </TableCell>
                )
              })}
            </TableRow>
          ))}
        </TableBody>
      </Table>
      <FieldDescription id={id + '-help'}>
        {t('Enter a nonnegative USD/second price for every displayed rate.')}
      </FieldDescription>
    </FieldGroup>
  )
}
