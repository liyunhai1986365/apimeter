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
import { useMemo } from 'react'
import { useQuery } from '@tanstack/react-query'
import { useViewerQueryKey } from '@/lib/viewer-query'
import { useStatus } from '@/hooks/use-status'
import {
  getPricing,
  getPricingForUserGroup,
  hydratePricingModels,
} from '../api'

export function usePricingData(userGroup?: string) {
  const { status } = useStatus()
  const requestedUserGroup = userGroup?.trim() || undefined

  const { data, isLoading, error, refetch } = useQuery({
    queryKey: useViewerQueryKey(
      'pricing',
      ...(requestedUserGroup ? ['user-group', requestedUserGroup] : [])
    ),
    queryFn: () =>
      requestedUserGroup
        ? getPricingForUserGroup(requestedUserGroup)
        : getPricing(),
    staleTime: 5 * 60 * 1000,
  })

  // Ensure rates never reach zero to prevent division errors
  const priceRate = useMemo(
    () => Math.max((status?.price as number) ?? 1, 0.001),
    [status?.price]
  )
  const usdExchangeRate = useMemo(
    () => Math.max((status?.usd_exchange_rate as number) ?? priceRate, 0.001),
    [status?.usd_exchange_rate, priceRate]
  )

  const models = useMemo(() => {
    if (!data?.data || !data?.vendors) return []
    return hydratePricingModels(data)
  }, [data])

  return {
    models,
    vendors: data?.vendors ?? [],
    userGroup: data?.user_group || undefined,
    groupRatio: data?.group_ratio ?? {},
    usableGroup: data?.usable_group ?? {},
    groupDisplay: data?.group_display ?? { categories: [], groups: [] },
    endpointMap: data?.supported_endpoint ?? {},
    autoGroups: data?.auto_groups ?? [],
    isLoading,
    error,
    refetch,
    priceRate,
    usdExchangeRate,
  }
}
