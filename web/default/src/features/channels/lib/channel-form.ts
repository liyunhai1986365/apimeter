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
import { z } from 'zod'
import { CHANNEL_STATUS, MODEL_FETCHABLE_TYPES } from '../constants'
import type {
  Channel,
  ChannelUpdatePayload,
  AssetCredentialsInput,
  AssetLibrarySettings,
} from '../types'
import {
  ARK_ASSET_DEFAULTS,
  parseAssetFixedQuery,
  validAssetEndpointPath,
} from './ark-compatible-assets'

const jsonArrayString = z.string().refine((value) => {
  const trimmed = value.trim()
  if (!trimmed) return true
  try {
    return Array.isArray(JSON.parse(trimmed))
  } catch {
    return false
  }
}, 'Must be a valid JSON array')

export const REQUEST_MODE_OPTIONS = [
  {
    label: 'OpenAI Chat',
    value: 'openai.chat',
    endpoint: 'POST /v1/chat/completions',
  },
  {
    label: 'OpenAI Image Generations',
    value: 'openai.image.generations',
    endpoint: 'POST /v1/images/generations',
  },
  {
    label: 'OpenAI Image Edits',
    value: 'openai.image.edits',
    endpoint: 'POST /v1/images/edits',
  },
  {
    label: 'OpenAI Video Generations',
    value: 'openai.video.generations',
    endpoint: 'POST /v1/video/generations',
  },
  {
    label: 'OpenAI Responses',
    value: 'openai.responses',
    endpoint: 'POST /v1/responses',
  },
  {
    label: 'Claude Messages',
    value: 'claude.messages',
    endpoint: 'POST /v1/messages',
  },
  {
    label: 'Gemini Generate Content',
    value: 'gemini.generate_content',
    endpoint: 'POST /v1beta/models/{model}:generateContent',
    aliases: ['POST /v1/models/{model}:generateContent'],
  },
]

export const CONVERSION_OPTION_OPENAI_CHAT_TO_IMAGE_GENERATIONS =
  'openai.chat_to_openai.image.generations'

export const CONVERSION_OPTION_GEMINI_GENERATE_CONTENT_TO_IMAGE_GENERATIONS =
  'gemini.generate_content_to_openai.image.generations'

export const CONVERSION_OPTION_OPENAI_IMAGE_GENERATIONS_TO_GEMINI =
  'openai.image.generations_to_gemini.generate_content'

export const CONVERSION_OPTIONS = [
  {
    label: 'OpenAI Chat to OpenAI Image Generations',
    value: CONVERSION_OPTION_OPENAI_CHAT_TO_IMAGE_GENERATIONS,
  },
  {
    label: 'Gemini Generate Content to OpenAI Image Generations',
    value: CONVERSION_OPTION_GEMINI_GENERATE_CONTENT_TO_IMAGE_GENERATIONS,
  },
  {
    label: 'OpenAI Image Generations to Gemini Generate Content',
    value: CONVERSION_OPTION_OPENAI_IMAGE_GENERATIONS_TO_GEMINI,
  },
]

export const FALLBACK_PROTOCOL_PROFILE_OPTIONS: {
  label: string
  value: string
  family?: string
}[] = [
  {
    family: 'SandAI',
    label: 'Sand AI · MAGI-2',
    value: 'sandai-official-magi-2',
  },
  {
    family: 'SandAI',
    label: 'Higgsfield · MAGI-2',
    value: 'sandai-higgsfield-magi-2',
  },
  {
    family: 'SandAI',
    label: 'ModelSell · MAGI-2',
    value: 'sandai-modelsell-magi-2',
  },
  {
    label: 'DashScope Wan3 Video',
    value: 'dashscope-wan3-video',
  },
  {
    label: 'Generic JSON Video Task',
    value: 'generic-video-json',
  },
  {
    label: 'HappyHorse Video',
    value: 'happyhorse-video',
  },
  {
    label: 'Doubao Seedance 2.0',
    family: 'Seedance',
    value: 'doubao-seedance-2',
  },
  {
    label: 'TokenStack Seedance',
    family: 'Seedance',
    value: 'seedance-tokenstack',
  },
  {
    label: 'Doubao Seedance 2.0 API Assets',
    family: 'Seedance',
    value: 'doubao-seedance-2-api-assets',
  },
  {
    label: 'Seedance2 Service Inference',
    family: 'Seedance',
    value: 'seedance2-service-inference',
  },
  {
    label: 'Seedance2 Ark Task Assets',
    family: 'Seedance',
    value: 'seedance2-ark-task-assets',
  },
  {
    label: 'Seedance 2.0 Modelsell',
    family: 'Seedance',
    value: 'seedance2-modelsell',
  },
  {
    label: 'Apixo GPT Image 2',
    value: 'apixo-gpt-image-2',
  },
  {
    label: 'Duomi Gemini Image',
    value: 'duomi-gemini-image',
  },
  {
    label: 'Moxing GPT Image 2',
    value: 'moxing-gpt-image-2',
  },
  {
    label: 'WaveSpeed Nano Banana Pro',
    value: 'wavespeed-nano-banana-pro',
  },
]

// ============================================================================
// Form Validation Schema
// ============================================================================

export const channelFormSchema = z
  .object({
    name: z.string().min(1, 'Channel name is required'),
    type: z.number().min(0, 'Channel type is required'),
    base_url: z.string().optional(),
    key: z.string(),
    openai_organization: z.string().optional(),
    models: z.string().min(1, 'At least one model is required'),
    group: z.array(z.string()).min(1, 'At least one group is required'),
    model_mapping: z.string().optional(),
    priority: z.number().optional(),
    weight: z.number().optional(),
    channel_ratio: z.number().min(0, 'Cost discount cannot be negative'),
    test_model: z.string().optional(),
    auto_ban: z.number().optional(),
    retry_enabled: z.boolean().optional(),
    status: z.number(),
    status_code_mapping: z.string().optional(),
    tag: z.string().optional(),
    remark: z
      .string()
      .max(255, 'Remark must be less than 255 characters')
      .optional(),
    setting: z.string().optional(),
    param_override: z.string().optional(),
    header_override: z.string().optional(),
    settings: z.string().optional(),
    other: z.string().optional(),
    // Multi-key options (not sent to backend directly)
    multi_key_mode: z.enum(['single', 'batch', 'multi_to_single']).optional(),
    multi_key_type: z.enum(['random', 'polling']).optional(),
    batch_add_set_key_prefix_2_name: z.boolean().optional(),
    key_mode: z.enum(['append', 'replace']).optional(), // For editing multi-key channels
    // Channel extra settings (stored in setting JSON, not sent directly)
    force_format: z.boolean().optional(),
    no_charge_empty_failure: z.boolean().optional(),
    thinking_to_content: z.boolean().optional(),
    proxy: z.string().optional(),
    pass_through_body_enabled: z.boolean().optional(),
    aws_bedrock_request_conversion_enabled: z.boolean().optional(),
    image_auto_convert_generation_with_image_to_edit: z.boolean().optional(),
    image_auto_convert_json_edit_to_multipart: z.boolean().optional(),
    openai_image_response_format: z.enum(['', 'url', 'b64_json']).optional(),
    system_prompt: z.string().optional(),
    system_prompt_override: z.boolean().optional(),
    retry_policy_rules: jsonArrayString.optional(),
    protocol_native_modes: z.array(z.string()).optional(),
    protocol_enabled_conversions: z.array(z.string()).optional(),
    protocol_profile_id: z.string().optional(),
    sand_account_id: z.string().optional(),
    sand_ark_enabled: z.boolean().optional(),
    sand_paths: z.record(z.string(), z.string()).optional(),
    protocol_project_name: z.string().optional(),
    asset_backend: z.string().optional(),
    asset_base_url: z.string().optional(),
    asset_auth_mode: z.string().optional(),
    asset_region: z.string().optional(),
    asset_endpoint_path: z.string().optional(),
    asset_api_version: z.string().optional(),
    asset_fixed_query: z.string().optional(),
    asset_pagination: z.enum(['page', 'cursor']).optional(),
    asset_api_key: z.string().optional(),
    asset_access_key_id: z.string().optional(),
    asset_secret_access_key: z.string().optional(),
    image_async_wait_timeout_seconds: z.number().min(0).optional(),
    // Type-specific settings (stored in settings JSON)
    is_enterprise_account: z.boolean().optional(), // OpenRouter specific
    vertex_project_id: z.string().optional(),
    vertex_api_version: z.enum(['v1', 'v1beta1']).optional(),
    tool_loss_policy: z.enum(['allow', 'safe', 'strict']).optional(),
    vertex_key_type: z.enum(['json', 'api_key']).optional(), // Vertex AI specific
    aws_key_type: z.enum(['ak_sk', 'api_key']).optional(), // AWS specific
    azure_responses_version: z.string().optional(), // Azure specific
    // Field passthrough controls (stored in settings JSON)
    allow_service_tier: z.boolean().optional(), // OpenAI/Anthropic
    disable_store: z.boolean().optional(), // OpenAI only
    allow_safety_identifier: z.boolean().optional(), // OpenAI only
    allow_include_obfuscation: z.boolean().optional(), // OpenAI: include usage obfuscation
    allow_inference_geo: z.boolean().optional(), // OpenAI/Anthropic: inference geography
    allow_speed: z.boolean().optional(), // Anthropic: speed mode control
    claude_beta_query: z.boolean().optional(), // Anthropic: beta query passthrough
    // Upstream model update settings (stored in settings JSON)
    upstream_model_update_check_enabled: z.boolean().optional(),
    upstream_model_update_auto_sync_enabled: z.boolean().optional(),
    upstream_model_update_ignored_models: z.string().optional(),
  })
  .superRefine((values, ctx) => {
    if (values.type === 999 && values.asset_backend === 'ark-compatible') {
      if (
        !validAssetEndpointPath(values.asset_endpoint_path?.trim() || '/api')
      ) {
        ctx.addIssue({
          code: 'custom',
          path: ['asset_endpoint_path'],
          message:
            'Use a path starting with / containing only letters, digits, /, _ or -',
        })
      }
      if (
        !/^[0-9]{4}-[0-9]{2}-[0-9]{2}$/.test(
          values.asset_api_version?.trim() || '2024-01-01'
        )
      ) {
        ctx.addIssue({
          code: 'custom',
          path: ['asset_api_version'],
          message: 'Use YYYY-MM-DD for the API version',
        })
      }
      try {
        parseAssetFixedQuery(values.asset_fixed_query || '{}')
      } catch {
        ctx.addIssue({
          code: 'custom',
          path: ['asset_fixed_query'],
          message:
            'Use a JSON object with string values; reserved parameters and credentials are not allowed',
        })
      }
    }
    if (
      values.type === 999 &&
      ((values.protocol_profile_id === 'seedance-tgxmaas' &&
        (!values.asset_backend || values.asset_backend === 'inherit')) ||
        values.asset_backend === 'tgxmaas' ||
        values.asset_backend === 'volcengine-assets') &&
      !values.protocol_project_name?.trim()
    ) {
      ctx.addIssue({
        code: 'custom',
        path: ['protocol_project_name'],
        message: 'ProjectName is required for this asset library',
      })
    }
  })

export type ChannelFormValues = z.infer<typeof channelFormSchema>

// ============================================================================
// Default Form Values
// ============================================================================

export const CHANNEL_FORM_DEFAULT_VALUES: ChannelFormValues = {
  name: '',
  type: 1,
  base_url: '',
  key: '',
  openai_organization: '',
  models: '',
  group: ['default'],
  model_mapping: '',
  priority: 0,
  weight: 0,
  channel_ratio: 1,
  test_model: '',
  auto_ban: 1,
  retry_enabled: true,
  status: CHANNEL_STATUS.ENABLED,
  status_code_mapping: '',
  tag: '',
  remark: '',
  setting: '',
  param_override: '',
  header_override: '',
  settings: '{}',
  other: '',
  multi_key_mode: 'single',
  multi_key_type: 'random',
  batch_add_set_key_prefix_2_name: false,
  key_mode: 'append',
  // Channel extra settings
  force_format: false,
  thinking_to_content: false,
  proxy: '',
  pass_through_body_enabled: false,
  aws_bedrock_request_conversion_enabled: false,
  image_auto_convert_generation_with_image_to_edit: true,
  image_auto_convert_json_edit_to_multipart: true,
  openai_image_response_format: '',
  system_prompt: '',
  system_prompt_override: false,
  retry_policy_rules: '[]',
  protocol_native_modes: [],
  protocol_enabled_conversions: [],
  protocol_profile_id: '',
  protocol_project_name: '',
  ...ARK_ASSET_DEFAULTS,
  asset_backend: 'inherit',
  asset_base_url: '',
  asset_auth_mode: 'channel_key',
  asset_region: 'cn-beijing',
  asset_api_key: '',
  asset_access_key_id: '',
  asset_secret_access_key: '',
  image_async_wait_timeout_seconds: undefined,
  // Type-specific settings
  is_enterprise_account: false,
  vertex_project_id: '',
  vertex_api_version: 'v1',
  tool_loss_policy: 'allow',
  vertex_key_type: 'json',
  aws_key_type: 'ak_sk',
  azure_responses_version: '',
  // Field passthrough controls
  allow_service_tier: false,
  disable_store: false,
  allow_safety_identifier: false,
  allow_include_obfuscation: false,
  allow_inference_geo: false,
  allow_speed: false,
  claude_beta_query: false,
  upstream_model_update_check_enabled: false,
  upstream_model_update_auto_sync_enabled: false,
  upstream_model_update_ignored_models: '',
}

export function divideChannelRatioBySupplierScale(ratio: number): number {
  if (!Number.isFinite(ratio)) return 0
  return Math.round((ratio / 7) * 1_000) / 1_000
}

// ============================================================================
// Transform Functions
// ============================================================================

/**
 * Transform Channel from API to Form default values
 */
export function transformChannelToFormDefaults(
  channel: Channel
): ChannelFormValues {
  // Parse channel extra settings from setting field
  let extraSettings = {
    no_charge_empty_failure: undefined as boolean | undefined,
    force_format: false,
    thinking_to_content: false,
    proxy: '',
    pass_through_body_enabled: false,
    aws_bedrock_request_conversion_enabled: false,
    image_auto_convert_generation_with_image_to_edit: true,
    image_auto_convert_json_edit_to_multipart: true,
    openai_image_response_format: '' as '' | 'url' | 'b64_json',
    system_prompt: '',
    system_prompt_override: false,
    retry_policy_rules: '[]',
    protocol_native_modes: [] as string[],
    protocol_enabled_conversions: [] as string[],
    protocol_profile_id: '',
    protocol_project_name: '',
    sand_account_id: '',
    sand_paths: {} as Record<string,string>,
    sand_ark_enabled: undefined as boolean | undefined,
    ...ARK_ASSET_DEFAULTS,
    asset_backend: 'inherit',
    asset_base_url: '',
    asset_auth_mode: 'channel_key',
    asset_region: 'cn-beijing',
    asset_api_key: '',
    asset_access_key_id: '',
    asset_secret_access_key: '',
    image_async_wait_timeout_seconds: undefined as number | undefined,
  }

  if (channel.setting) {
    try {
      const parsed = JSON.parse(channel.setting)
      extraSettings = {
        no_charge_empty_failure:
          typeof parsed.no_charge_empty_failure === 'boolean'
            ? parsed.no_charge_empty_failure
            : undefined,
        force_format: parsed.force_format || false,
        thinking_to_content: parsed.thinking_to_content || false,
        proxy: parsed.proxy || '',
        pass_through_body_enabled: parsed.pass_through_body_enabled || false,
        aws_bedrock_request_conversion_enabled:
          parsed.aws_bedrock_request_conversion_enabled === true,
        image_auto_convert_generation_with_image_to_edit:
          typeof parsed.image_auto_convert_generation_with_image_to_edit ===
          'boolean'
            ? parsed.image_auto_convert_generation_with_image_to_edit
            : true,
        image_auto_convert_json_edit_to_multipart:
          typeof parsed.image_auto_convert_json_edit_to_multipart === 'boolean'
            ? parsed.image_auto_convert_json_edit_to_multipart
            : true,
        openai_image_response_format:
          parsed.openai_image_response_format === 'url' ||
          parsed.openai_image_response_format === 'b64_json'
            ? parsed.openai_image_response_format
            : '',
        system_prompt: parsed.system_prompt || '',
        system_prompt_override: parsed.system_prompt_override || false,
        retry_policy_rules: Array.isArray(parsed.retry_policy_rules)
          ? JSON.stringify(parsed.retry_policy_rules, null, 2)
          : '[]',
        protocol_native_modes: Array.isArray(parsed.protocol?.native_modes)
          ? parsed.protocol.native_modes
          : [],
        protocol_enabled_conversions: Array.isArray(
          parsed.protocol?.enabled_conversions
        )
          ? parsed.protocol.enabled_conversions
          : [],
        asset_endpoint_path:
          parsed.protocol?.asset_library?.ark_compatible?.endpoint_path ||
          ARK_ASSET_DEFAULTS.asset_endpoint_path,
        asset_api_version:
          parsed.protocol?.asset_library?.ark_compatible?.api_version ||
          ARK_ASSET_DEFAULTS.asset_api_version,
        asset_fixed_query: JSON.stringify(
          parsed.protocol?.asset_library?.ark_compatible?.fixed_query || {},
          null,
          2
        ),
        asset_pagination:
          parsed.protocol?.asset_library?.ark_compatible?.pagination ||
          ARK_ASSET_DEFAULTS.asset_pagination,
        asset_backend: parsed.protocol?.asset_library?.backend || 'inherit',
        asset_base_url: parsed.protocol?.asset_library?.base_url || '',
        asset_auth_mode:
          parsed.protocol?.asset_library?.auth_mode || 'channel_key',
        asset_region: parsed.protocol?.asset_library?.region || 'cn-beijing',
        asset_api_key: '',
        asset_access_key_id: '',
        asset_secret_access_key: '',
        protocol_profile_id:
          typeof parsed.protocol?.profile_id === 'string'
            ? parsed.protocol.profile_id
            : '',
        sand_account_id: parsed.protocol?.sand?.account_id || '',
        sand_paths: parsed.protocol?.sand?.paths || {},
        sand_ark_enabled: parsed.protocol?.sand?.ark_enabled,
        protocol_project_name:
          typeof parsed.protocol?.project_name === 'string'
            ? parsed.protocol.project_name
            : '',
        image_async_wait_timeout_seconds:
          typeof parsed.protocol?.image_async_wait_timeout_seconds === 'number'
            ? parsed.protocol.image_async_wait_timeout_seconds
            : undefined,
      }
    } catch (error) {
      // eslint-disable-next-line no-console
      console.error('Failed to parse channel setting:', error)
    }
  }

  // Parse type-specific settings from settings field
  let vertexProjectId = ''
  let vertexApiVersion: 'v1' | 'v1beta1' = 'v1'
  let toolLossPolicy: 'allow' | 'safe' | 'strict' = 'allow'
  let vertexKeyType: 'json' | 'api_key' = 'json'
  let azureResponsesVersion = ''
  let isEnterpriseAccount = false
  let awsKeyType: 'ak_sk' | 'api_key' = 'ak_sk'
  let allowServiceTier = false
  let disableStore = false
  let allowSafetyIdentifier = false
  let allowIncludeObfuscation = false
  let allowInferenceGeo = false
  let allowSpeed = false
  let claudeBetaQuery = false
  let upstreamModelUpdateCheckEnabled = false
  let upstreamModelUpdateAutoSyncEnabled = false
  let upstreamModelUpdateIgnoredModels = ''

  if (channel.settings) {
    try {
      const parsed = JSON.parse(channel.settings)
      vertexProjectId = parsed.vertex_project_id || ''
      vertexApiVersion = parsed.vertex_api_version || 'v1'
      toolLossPolicy = parsed.tool_loss_policy || 'allow'
      vertexKeyType = parsed.vertex_key_type || 'json'
      azureResponsesVersion = parsed.azure_responses_version || ''
      isEnterpriseAccount = parsed.openrouter_enterprise === true
      awsKeyType = parsed.aws_key_type || 'ak_sk'
      allowServiceTier = parsed.allow_service_tier === true
      disableStore = parsed.disable_store === true
      allowSafetyIdentifier = parsed.allow_safety_identifier === true
      allowIncludeObfuscation = parsed.allow_include_obfuscation === true
      allowInferenceGeo = parsed.allow_inference_geo === true
      allowSpeed = parsed.allow_speed === true
      claudeBetaQuery = parsed.claude_beta_query === true
      upstreamModelUpdateCheckEnabled =
        parsed.upstream_model_update_check_enabled === true
      upstreamModelUpdateAutoSyncEnabled =
        parsed.upstream_model_update_auto_sync_enabled === true
      upstreamModelUpdateIgnoredModels = Array.isArray(
        parsed.upstream_model_update_ignored_models
      )
        ? parsed.upstream_model_update_ignored_models.join(',')
        : ''
    } catch (error) {
      // eslint-disable-next-line no-console
      console.error('Failed to parse channel settings:', error)
    }
  }

  return {
    name: channel.name || '',
    type: channel.type,
    base_url: channel.base_url || '',
    key: '', // Never populate key from backend for security
    openai_organization: channel.openai_organization || '',
    models: channel.models || '',
    group: parseGroups(channel.group || 'default'),
    model_mapping: channel.model_mapping || '',
    priority: channel.priority || 0,
    weight: channel.weight || 0,
    channel_ratio: channel.channel_ratio ?? 1,
    test_model: channel.test_model || '',
    auto_ban: channel.auto_ban ?? 1,
    retry_enabled: channel.retry_enabled !== false,
    status: channel.status,
    status_code_mapping: channel.status_code_mapping || '',
    tag: channel.tag || '',
    remark: channel.remark || '',
    setting: channel.setting || '',
    param_override: channel.param_override || '',
    header_override: channel.header_override || '',
    settings: channel.settings || '{}',
    other: channel.other || '',
    multi_key_mode: 'single',
    multi_key_type: channel.channel_info.multi_key_mode || 'random',
    batch_add_set_key_prefix_2_name: false,
    key_mode: 'append', // Default to append mode for editing multi-key channels
    // Channel extra settings
    ...extraSettings,
    // Type-specific settings
    is_enterprise_account: isEnterpriseAccount,
    vertex_project_id: vertexProjectId,
    vertex_api_version: vertexApiVersion,
    tool_loss_policy: toolLossPolicy,
    vertex_key_type: vertexKeyType,
    azure_responses_version: azureResponsesVersion,
    aws_key_type: awsKeyType,
    allow_service_tier: allowServiceTier,
    disable_store: disableStore,
    allow_include_obfuscation: allowIncludeObfuscation,
    allow_inference_geo: allowInferenceGeo,
    allow_speed: allowSpeed,
    claude_beta_query: claudeBetaQuery,
    allow_safety_identifier: allowSafetyIdentifier,
    upstream_model_update_check_enabled: upstreamModelUpdateCheckEnabled,
    upstream_model_update_auto_sync_enabled: upstreamModelUpdateAutoSyncEnabled,
    upstream_model_update_ignored_models: upstreamModelUpdateIgnoredModels,
  }
}

/**
 * Build the setting JSON string from form extra settings
 */
function buildSettingJSON(formData: ChannelFormValues): string {
  const protocol: {
    native_modes: string[]
    enabled_conversions: string[]
    profile_id?: string
    sand?: { account_id?: string; ark_enabled?: boolean; paths: Record<string, string> }
    project_name?: string
    asset_library?: AssetLibrarySettings
    image_async_wait_timeout_seconds?: number
  } = {
    native_modes: formData.protocol_native_modes || [],
    enabled_conversions: formData.protocol_enabled_conversions || [],
  }
  if (formData.image_async_wait_timeout_seconds !== undefined) {
    protocol.image_async_wait_timeout_seconds =
      formData.image_async_wait_timeout_seconds
  }
  if (formData.protocol_profile_id?.trim()) {
    protocol.profile_id = formData.protocol_profile_id.trim()
    if (formData.type === 999 && ['sand-xinglang-v1', 'sandai-official-magi-2', 'sandai-official-magi-2-receipts'].includes(protocol.profile_id)) {
      protocol.sand = {
        account_id: formData.sand_account_id?.trim() || undefined,
        ark_enabled: formData.sand_ark_enabled,
        paths: Object.fromEntries(Object.entries(formData.sand_paths || {}).filter(([, path]) => path.trim())),
      }
    }
  }

  if (
    formData.type === 999 &&
    (protocol.profile_id === 'seedance-tgxmaas' ||
      (formData.asset_backend &&
        !['inherit', 'disabled'].includes(formData.asset_backend))) &&
    formData.protocol_project_name?.trim()
  ) {
    protocol.project_name = formData.protocol_project_name.trim()
  }

  if (
    formData.type === 999 &&
    formData.asset_backend &&
    formData.asset_backend !== 'inherit'
  ) {
    protocol.asset_library = {
      backend: formData.asset_backend,
      base_url: formData.asset_base_url?.trim(),
      auth_mode:
        formData.asset_backend === 'volcengine-assets'
          ? 'aksk'
          : formData.asset_auth_mode || 'channel_key',
      region: formData.asset_region?.trim() || 'cn-beijing',
    }
    if (formData.asset_backend === 'ark-compatible') {
      protocol.asset_library.ark_compatible = {
        endpoint_path: formData.asset_endpoint_path?.trim() || '/api',
        api_version: formData.asset_api_version?.trim() || '2024-01-01',
        fixed_query: parseAssetFixedQuery(formData.asset_fixed_query || '{}'),
        pagination: formData.asset_pagination || 'page',
      }
    }
  }

  const settingObj = {
    no_charge_empty_failure: formData.no_charge_empty_failure,
    force_format: formData.force_format || false,
    thinking_to_content: formData.thinking_to_content || false,
    proxy: formData.proxy || '',
    pass_through_body_enabled: formData.pass_through_body_enabled || false,
    aws_bedrock_request_conversion_enabled:
      (formData.type === 14 || formData.type === 33) &&
      formData.aws_bedrock_request_conversion_enabled === true,
    image_auto_convert_generation_with_image_to_edit:
      formData.image_auto_convert_generation_with_image_to_edit !== false,
    image_auto_convert_json_edit_to_multipart:
      formData.image_auto_convert_json_edit_to_multipart !== false,
    openai_image_response_format: formData.openai_image_response_format || '',
    system_prompt: formData.system_prompt || '',
    system_prompt_override: formData.system_prompt_override || false,
    retry_policy_rules: formData.retry_policy_rules?.trim()
      ? JSON.parse(formData.retry_policy_rules)
      : [],
    protocol,
  }
  return JSON.stringify(settingObj)
}

/**
 * Build the settings JSON string (for type-specific config like vertex_key_type)
 */
function buildSettingsJSON(formData: ChannelFormValues): string {
  let settingsObj: Record<string, unknown> = {}

  // Try to parse existing settings first
  if (formData.settings && formData.settings !== '{}') {
    try {
      settingsObj = JSON.parse(formData.settings)
    } catch (error) {
      // eslint-disable-next-line no-console
      console.error('Failed to parse existing settings:', error)
    }
  }

  // Add vertex_key_type for Vertex AI channels (type 41)
  if (formData.type === 41) {
    settingsObj.vertex_key_type = formData.vertex_key_type || 'json'
    settingsObj.vertex_project_id = formData.vertex_project_id?.trim() || ''
    settingsObj.vertex_api_version = formData.vertex_api_version || 'v1'
  } else if ('vertex_key_type' in settingsObj) {
    delete settingsObj.vertex_key_type
  }

  if (formData.type !== 41) {
    delete settingsObj.vertex_project_id
    delete settingsObj.vertex_api_version
  }
  settingsObj.tool_loss_policy = formData.tool_loss_policy || 'allow'

  // Add azure_responses_version for Azure channels (type 3)
  if (formData.type === 3 && formData.azure_responses_version) {
    settingsObj.azure_responses_version = formData.azure_responses_version
  } else if ('azure_responses_version' in settingsObj) {
    delete settingsObj.azure_responses_version
  }

  // Add enterprise account setting for OpenRouter (type 20)
  if (formData.type === 20) {
    settingsObj.openrouter_enterprise = formData.is_enterprise_account === true
  } else if ('openrouter_enterprise' in settingsObj) {
    delete settingsObj.openrouter_enterprise
  }

  // Add aws_key_type for AWS channels (type 33)
  if (formData.type === 33) {
    settingsObj.aws_key_type = formData.aws_key_type || 'ak_sk'
  } else if ('aws_key_type' in settingsObj) {
    delete settingsObj.aws_key_type
  }

  // Field passthrough controls:
  // - OpenAI (type 1) and Anthropic (type 14): allow_service_tier
  // - OpenAI only: disable_store, allow_safety_identifier
  if (formData.type === 1 || formData.type === 14) {
    settingsObj.allow_service_tier = formData.allow_service_tier === true
  } else if ('allow_service_tier' in settingsObj) {
    delete settingsObj.allow_service_tier
  }

  if (formData.type === 1) {
    settingsObj.disable_store = formData.disable_store === true
    settingsObj.allow_safety_identifier =
      formData.allow_safety_identifier === true
    settingsObj.allow_include_obfuscation =
      formData.allow_include_obfuscation === true
    settingsObj.allow_inference_geo = formData.allow_inference_geo === true
  } else {
    if ('disable_store' in settingsObj) delete settingsObj.disable_store
    if ('allow_safety_identifier' in settingsObj)
      delete settingsObj.allow_safety_identifier
    if ('allow_include_obfuscation' in settingsObj)
      delete settingsObj.allow_include_obfuscation
    if (formData.type !== 14 && 'allow_inference_geo' in settingsObj)
      delete settingsObj.allow_inference_geo
  }

  // Anthropic (type 14): claude_beta_query, allow_inference_geo, allow_speed
  if (formData.type === 14) {
    settingsObj.allow_inference_geo = formData.allow_inference_geo === true
    settingsObj.allow_speed = formData.allow_speed === true
    settingsObj.claude_beta_query = formData.claude_beta_query === true
  } else {
    if ('allow_speed' in settingsObj) delete settingsObj.allow_speed
    if ('claude_beta_query' in settingsObj) delete settingsObj.claude_beta_query
  }

  // Upstream model update settings (for model-fetchable channel types)
  if (MODEL_FETCHABLE_TYPES.has(formData.type)) {
    settingsObj.upstream_model_update_check_enabled =
      formData.upstream_model_update_check_enabled === true
    settingsObj.upstream_model_update_auto_sync_enabled =
      settingsObj.upstream_model_update_check_enabled === true &&
      formData.upstream_model_update_auto_sync_enabled === true
    settingsObj.upstream_model_update_ignored_models = Array.from(
      new Set(
        String(formData.upstream_model_update_ignored_models || '')
          .split(',')
          .map((model) => model.trim())
          .filter(Boolean)
      )
    )
    if (
      !Array.isArray(settingsObj.upstream_model_update_last_detected_models) ||
      settingsObj.upstream_model_update_check_enabled !== true
    ) {
      settingsObj.upstream_model_update_last_detected_models = []
    }
    if (typeof settingsObj.upstream_model_update_last_check_time !== 'number') {
      settingsObj.upstream_model_update_last_check_time = 0
    }
  }

  return JSON.stringify(settingsObj)
}

/**
 * Transform form data to API payload for creating channel
 */
export function transformFormDataToCreatePayload(formData: ChannelFormValues): {
  mode: 'single' | 'batch' | 'multi_to_single'
  multi_key_mode?: 'random' | 'polling'
  batch_add_set_key_prefix_2_name?: boolean
  channel: Partial<Channel>
  asset_credentials?: AssetCredentialsInput
} {
  const mode = formData.multi_key_mode || 'single'

  const channel: Partial<Channel> = {
    name: formData.name,
    type: formData.type,
    base_url: formData.base_url || null,
    key: formData.key,
    openai_organization: formData.openai_organization || null,
    models: formData.models,
    group: formatGroups(formData.group),
    model_mapping: formData.model_mapping || null,
    priority: formData.priority || null,
    weight: formData.weight || null,
    channel_ratio: formData.channel_ratio,
    test_model: formData.test_model || null,
    auto_ban: formData.auto_ban ?? 1,
    retry_enabled: formData.retry_enabled !== false,
    status: formData.status,
    status_code_mapping: formData.status_code_mapping || null,
    tag: formData.tag || null,
    remark: formData.remark || '',
    setting: buildSettingJSON(formData),
    param_override: formData.param_override || null,
    header_override: formData.header_override || null,
    settings: buildSettingsJSON(formData),
    other: formData.other || '',
  }

  // Clean up empty strings to null for optional fields
  Object.keys(channel).forEach((key) => {
    if (channel[key as keyof typeof channel] === '') {
      ;(channel as Record<string, unknown>)[key] = null
    }
  })

  return {
    mode,
    multi_key_mode:
      mode === 'multi_to_single' ? formData.multi_key_type : undefined,
    batch_add_set_key_prefix_2_name:
      mode === 'batch' ? formData.batch_add_set_key_prefix_2_name : undefined,
    channel,
    asset_credentials: buildAssetCredentials(formData),
  }
}

/**
 * Transform form data to API payload for updating channel
 */
export function transformFormDataToUpdatePayload(
  formData: ChannelFormValues,
  channelId: number
): ChannelUpdatePayload {
  const payload: ChannelUpdatePayload = {
    id: channelId,
    asset_credentials: buildAssetCredentials(formData),
    name: formData.name,
    type: formData.type,
    base_url: formData.base_url || null,
    openai_organization: formData.openai_organization || null,
    models: formData.models,
    group: formatGroups(formData.group),
    model_mapping: formData.model_mapping || null,
    priority: formData.priority ?? 0,
    weight: formData.weight ?? 0,
    channel_ratio: formData.channel_ratio,
    test_model: formData.test_model || null,
    auto_ban: formData.auto_ban ?? 1,
    retry_enabled: formData.retry_enabled !== false,
    status_code_mapping: formData.status_code_mapping || null,
    tag: formData.tag || null,
    remark: formData.remark || '',
    setting: buildSettingJSON(formData),
    param_override: formData.param_override || null,
    header_override: formData.header_override || null,
    settings: buildSettingsJSON(formData),
    other: formData.other || '',
  }

  // Only include key if it was changed (not empty)
  if (formData.key && formData.key.trim()) {
    payload.key = formData.key
  }

  // Clean up empty strings to null for optional fields
  Object.keys(payload).forEach((key) => {
    if (payload[key as keyof typeof payload] === '') {
      ;(payload as Record<string, unknown>)[key] = null
    }
  })

  // Send explicit empty strings for nullable fields so GORM updates can clear them.
  payload.base_url = formData.base_url || ''
  payload.openai_organization = formData.openai_organization || ''
  payload.test_model = formData.test_model || ''
  payload.tag = formData.tag || ''
  payload.remark = formData.remark || ''
  payload.model_mapping = formData.model_mapping || ''
  payload.status_code_mapping = formData.status_code_mapping || ''
  payload.param_override = formData.param_override || ''
  payload.header_override = formData.header_override || ''

  return payload
}

// ============================================================================
// Validation Helpers
// ============================================================================

/**
 * Validate JSON string
 */
export function validateJSON(value: string): boolean {
  if (!value || value.trim() === '') return true
  try {
    JSON.parse(value)
    return true
  } catch {
    return false
  }
}

/**
 * Validate model mapping format
 */
export function validateModelMapping(value: string): boolean {
  if (!value || value.trim() === '') return true
  return validateJSON(value)
}

/**
 * Parse models string to array
 */
export function parseModels(models: string): string[] {
  if (!models) return []
  return models
    .split(',')
    .map((m) => m.trim())
    .filter((m) => m.length > 0)
}

/**
 * Parse groups string to array
 */
export function parseGroups(groups: string): string[] {
  if (!groups) return []
  return groups
    .split(',')
    .map((g) => g.trim())
    .filter((g) => g.length > 0)
}

/**
 * Format models array to string
 */
export function formatModels(models: string[]): string {
  return models.join(',')
}

/**
 * Format groups array to string
 */
export function formatGroups(groups: string[]): string {
  return groups.join(',')
}

function buildAssetCredentials(
  values: ChannelFormValues
): AssetCredentialsInput | undefined {
  if (
    values.type !== 999 ||
    !values.asset_backend ||
    ['inherit', 'disabled'].includes(values.asset_backend)
  )
    return undefined
  if (values.asset_backend === 'volcengine-assets') {
    if (
      !values.asset_access_key_id?.trim() &&
      !values.asset_secret_access_key?.trim()
    )
      return undefined
    return {
      access_key_id: values.asset_access_key_id?.trim(),
      secret_access_key: values.asset_secret_access_key?.trim(),
    }
  }
  if (values.asset_auth_mode === 'api_key' && values.asset_api_key?.trim())
    return { api_key: values.asset_api_key.trim() }
  return undefined
}
