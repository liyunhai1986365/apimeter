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

import {
  STORAGE_KEYS,
  DEFAULT_CONFIG,
} from '../../constants/playground.constants.js';

export function playgroundOwner(user) {
  if (!Number.isInteger(user?.id) || user.id <= 0) return null;
  return `${user.id}:${user.parent_user_id || 0}`;
}

export function currentPlaygroundOwner() {
  try {
    return playgroundOwner(JSON.parse(localStorage.getItem('user')));
  } catch {
    return null;
  }
}

export function createPlaygroundStorage(user) {
  const owner = playgroundOwner(user);
  let mounted = true;
  const isCurrent = () =>
    mounted && owner !== null && owner === currentPlaygroundOwner();
  const key = (name) => `playground:classic:${owner}:${name}`;

  function read(name) {
    if (!isCurrent()) return null;
    try {
      return JSON.parse(localStorage.getItem(key(name)));
    } catch {
      return null;
    }
  }

  function write(name, value) {
    if (!isCurrent()) return;
    try {
      if (value === null) localStorage.removeItem(key(name));
      else localStorage.setItem(key(name), JSON.stringify(value));
    } catch (error) {
      console.error('保存配置失败:', error);
    }
  }

  function loadConfig() {
    const saved = read(STORAGE_KEYS.CONFIG);
    if (!saved) return DEFAULT_CONFIG;
    const inputs = { ...DEFAULT_CONFIG.inputs, ...saved.inputs };
    const maxTokens = parseInt(inputs.max_tokens, 10);
    if (!Number.isNaN(maxTokens)) inputs.max_tokens = maxTokens;
    return {
      ...DEFAULT_CONFIG,
      ...saved,
      inputs,
      parameterEnabled: {
        ...DEFAULT_CONFIG.parameterEnabled,
        ...saved.parameterEnabled,
      },
    };
  }

  return {
    userId: user?.id,
    isCurrent,
    setMounted(value) {
      mounted = value;
    },
    loadConfig,
    saveConfig: (config) =>
      write(STORAGE_KEYS.CONFIG, {
        ...config,
        timestamp: new Date().toISOString(),
      }),
    clearConfig: () => write(STORAGE_KEYS.CONFIG, null),
    getConfigTimestamp: () => read(STORAGE_KEYS.CONFIG)?.timestamp,
    loadMessages: () => {
      const saved = read(STORAGE_KEYS.MESSAGES);
      return Array.isArray(saved?.messages) ? saved.messages : null;
    },
    saveMessages: (messages) =>
      write(STORAGE_KEYS.MESSAGES, {
        messages,
        timestamp: new Date().toISOString(),
      }),
    clearMessages: () => write(STORAGE_KEYS.MESSAGES, null),
  };
}

/**
 * 导出配置为 JSON 文件（包含消息）
 * @param {Object} config - 要导出的配置
 * @param {Array} messages - 要导出的消息
 */
export const exportConfig = (config, messages = null) => {
  try {
    const configToExport = {
      ...config,
      messages,
      exportTime: new Date().toISOString(),
      version: '1.0',
    };

    const dataStr = JSON.stringify(configToExport, null, 2);
    const dataBlob = new Blob([dataStr], { type: 'application/json' });

    const link = document.createElement('a');
    link.href = URL.createObjectURL(dataBlob);
    link.download = `playground-config-${new Date().toISOString().split('T')[0]}.json`;
    link.click();

    URL.revokeObjectURL(link.href);
  } catch (error) {
    console.error('导出配置失败:', error);
  }
};

/**
 * 从文件导入配置（包含消息）
 * @param {File} file - 包含配置的 JSON 文件
 * @returns {Promise<Object>} 导入的配置对象
 */
export const importConfig = (file) => {
  return new Promise((resolve, reject) => {
    try {
      const reader = new FileReader();
      reader.onload = (e) => {
        try {
          const importedConfig = JSON.parse(e.target.result);

          if (importedConfig.inputs && importedConfig.parameterEnabled) {
            resolve(importedConfig);
          } else {
            reject(new Error('配置文件格式无效'));
          }
        } catch (parseError) {
          reject(new Error('解析配置文件失败: ' + parseError.message));
        }
      };
      reader.onerror = () => reject(new Error('读取文件失败'));
      reader.readAsText(file);
    } catch (error) {
      reject(new Error('导入配置失败: ' + error.message));
    }
  });
};
