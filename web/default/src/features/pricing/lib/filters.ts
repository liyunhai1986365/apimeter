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
import {
  SORT_OPTIONS,
  FILTER_ALL,
  QUOTA_TYPES,
  QUOTA_TYPE_VALUES,
  ENDPOINT_TYPES,
  MODALITY_TYPES,
  MODEL_CATEGORIES,
} from '../constants'
import type { Modality, PricingModel } from '../types'
import { inferModelMetadata } from './model-metadata'
import { parseVideoUsagePricing } from './video-usage-pricing'

// ----------------------------------------------------------------------------
// Filter Utilities
// ----------------------------------------------------------------------------

/**
 * Filter models by search query
 */
export function filterBySearch(
  models: PricingModel[],
  query: string
): PricingModel[] {
  if (!query) return models

  const lowerQuery = query.toLowerCase()
  return models.filter(
    (m) =>
      m.model_name?.toLowerCase().includes(lowerQuery) ||
      m.description?.toLowerCase().includes(lowerQuery) ||
      m.tags?.toLowerCase().includes(lowerQuery) ||
      m.vendor_name?.toLowerCase().includes(lowerQuery) ||
      m.alias_models?.some((alias) => alias.toLowerCase().includes(lowerQuery))
  )
}

/**
 * Filter models by vendor
 */
export function filterByVendor(
  models: PricingModel[],
  vendor: string
): PricingModel[] {
  if (vendor === FILTER_ALL) return models
  return models.filter((m) => m.vendor_name === vendor)
}

/**
 * Filter models by group
 */
export function filterByGroup(
  models: PricingModel[],
  group: string
): PricingModel[] {
  if (group === FILTER_ALL) return models
  return models.filter((m) => m.enable_groups?.includes(group))
}

export function getModelQuotaType(model: PricingModel) {
  if (
    model.billing_mode === 'tiered_expr' &&
    model.billing_expr &&
    parseVideoUsagePricing(model.billing_expr)
  ) {
    return QUOTA_TYPES.VIDEO_SECONDS
  }
  if (model.quota_type === QUOTA_TYPE_VALUES.TOKEN) return QUOTA_TYPES.TOKEN
  if (model.quota_type === QUOTA_TYPE_VALUES.REQUEST) return QUOTA_TYPES.REQUEST
  return undefined
}

export function filterByQuotaType(
  models: PricingModel[],
  quotaType: string
): PricingModel[] {
  if (quotaType === QUOTA_TYPES.ALL) return models
  const targetType =
    quotaType === QUOTA_TYPES.TOKEN || quotaType === QUOTA_TYPES.VIDEO_SECONDS
      ? quotaType
      : QUOTA_TYPES.REQUEST
  return models.filter((model) => getModelQuotaType(model) === targetType)
}

/**
 * Filter models by endpoint type
 */
export function filterByEndpointType(
  models: PricingModel[],
  endpointType: string
): PricingModel[] {
  if (endpointType === ENDPOINT_TYPES.ALL) return models
  return models.filter((m) =>
    m.supported_endpoint_types?.includes(endpointType)
  )
}

/**
 * Filter models by model category
 */
export function filterByCategory(
  models: PricingModel[],
  category: string
): PricingModel[] {
  if (category === MODEL_CATEGORIES.ALL) return models
  return models.filter(
    (m) => (m.category || MODEL_CATEGORIES.TEXT) === category
  )
}

/**
 * Filter models by inferred or explicit input modality
 */
export function filterByInputModality(
  models: PricingModel[],
  modality: string
): PricingModel[] {
  if (modality === MODALITY_TYPES.ALL) return models
  return models.filter((m) =>
    inferModelMetadata(m).input_modalities.includes(modality as Modality)
  )
}

/**
 * Filter models by inferred or explicit output modality
 */
export function filterByOutputModality(
  models: PricingModel[],
  modality: string
): PricingModel[] {
  if (modality === MODALITY_TYPES.ALL) return models
  return models.filter((m) =>
    inferModelMetadata(m).output_modalities.includes(modality as Modality)
  )
}

/**
 * Get model price for sorting
 */
function getModelPrice(model: PricingModel): number {
  return model.quota_type === 0 ? model.model_ratio : model.model_price || 0
}

function compareModelOrder(a: PricingModel, b: PricingModel): number {
  const metadataDelta =
    Number(Boolean(b.has_metadata)) - Number(Boolean(a.has_metadata))
  if (metadataDelta !== 0) return metadataDelta
  const orderDelta = (a.sort_order || 0) - (b.sort_order || 0)
  if (orderDelta !== 0) return orderDelta
  const updatedDelta = (b.updated_time || 0) - (a.updated_time || 0)
  if (updatedDelta !== 0) return updatedDelta
  return (a.model_name || '').localeCompare(b.model_name || '')
}

/**
 * Sort models by specified option
 */
export function sortModels(
  models: PricingModel[],
  sortBy: string
): PricingModel[] {
  const sorted = [...models]

  switch (sortBy) {
    case SORT_OPTIONS.NAME:
      sorted.sort(compareModelOrder)
      break
    case SORT_OPTIONS.PRICE_LOW:
      sorted.sort((a, b) => getModelPrice(a) - getModelPrice(b))
      break
    case SORT_OPTIONS.PRICE_HIGH:
      sorted.sort((a, b) => getModelPrice(b) - getModelPrice(a))
      break
  }

  return sorted
}

/**
 * Apply all filters and sorting to models
 */
export function filterAndSortModels(
  models: PricingModel[],
  filters: {
    search: string
    vendor: string
    group: string
    quotaType: string
    endpointType: string
    category: string
    tag: string
    inputModality: string
    outputModality: string
    sortBy: string
  }
): PricingModel[] {
  let result = filterBySearch(models, filters.search)
  result = filterByVendor(result, filters.vendor)
  result = filterByGroup(result, filters.group)
  result = filterByQuotaType(result, filters.quotaType)
  result = filterByEndpointType(result, filters.endpointType)
  result = filterByCategory(result, filters.category)
  result = filterByTag(result, filters.tag)
  result = filterByInputModality(result, filters.inputModality)
  result = filterByOutputModality(result, filters.outputModality)
  result = sortModels(result, filters.sortBy)

  return result
}

/**
 * Parse tags from comma-separated string
 */
export function parseTags(tagsString?: string): string[] {
  if (!tagsString) return []
  return tagsString
    .split(/[,;|\s]+/)
    .map((t) => t.trim())
    .filter(Boolean)
}

/**
 * Extract all unique tags from models
 */
export function extractAllTags(models: PricingModel[]): string[] {
  const tagSet = new Set<string>()

  models.forEach((model) => {
    if (model.tags) {
      const tags = parseTags(model.tags)
      tags.forEach((tag) => {
        tagSet.add(tag.toLowerCase())
      })
    }
  })

  return Array.from(tagSet).sort((a, b) => a.localeCompare(b))
}

/**
 * Filter models by tag
 */
export function filterByTag(
  models: PricingModel[],
  tag: string
): PricingModel[] {
  if (tag === FILTER_ALL) return models

  const tagLower = tag.toLowerCase()
  return models.filter((m) => {
    if (!m.tags) return false
    const modelTags = parseTags(m.tags).map((t) => t.toLowerCase())
    return modelTags.includes(tagLower)
  })
}
