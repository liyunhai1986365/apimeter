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

import assert from 'node:assert/strict';
import { test } from 'node:test';
import { createPlaygroundStorage, importConfig } from './configStorage.js';

test('classic messages, configs and delayed writes are bound to their account and workspace', (t) => {
  const values = new Map();
  const storage = {
    getItem: (key) => values.get(key) ?? null,
    setItem: (key, value) => values.set(key, value),
    removeItem: (key) => values.delete(key),
  };
  const original = Object.getOwnPropertyDescriptor(globalThis, 'localStorage');
  Object.defineProperty(globalThis, 'localStorage', {
    configurable: true,
    value: storage,
  });
  t.after(() => {
    if (original) Object.defineProperty(globalThis, 'localStorage', original);
    else Reflect.deleteProperty(globalThis, 'localStorage');
  });
  const user = { id: 1, parent_user_id: 10 };
  const other = { ...user, id: 2 };
  storage.setItem(
    'playground_messages',
    JSON.stringify({ messages: ['unknown owner'] }),
  );
  storage.setItem('user', JSON.stringify(user));
  const first = createPlaygroundStorage(user);
  assert.equal(first.loadMessages(), null);
  first.saveMessages(['private A']);
  first.saveConfig({ inputs: { model: 'only A' } });
  storage.setItem('user', JSON.stringify(other));
  assert.equal(first.isCurrent(), false);
  first.clearMessages();
  const second = createPlaygroundStorage(other);
  assert.equal(second.loadMessages(), null);
  assert.notEqual(second.loadConfig().inputs.model, 'only A');
  second.saveMessages(['private B']);
  second.clearConfig();
  assert.deepEqual(second.loadMessages(), ['private B']);
  storage.setItem('user', JSON.stringify({ ...user, parent_user_id: 20 }));
  assert.equal(
    createPlaygroundStorage({ ...user, parent_user_id: 20 }).loadMessages(),
    null,
  );
  first.setMounted(false);
  storage.setItem('user', JSON.stringify(user));
  first.saveMessages(['late response']);
  const restored = createPlaygroundStorage(user);
  assert.deepEqual(restored.loadMessages(), ['private A']);
  assert.equal(restored.loadConfig().inputs.model, 'only A');
  storage.removeItem('user');
  assert.equal(restored.isCurrent(), false);
});

test('reading an import file leaves messages untouched until the user confirms', async (t) => {
  const original = Object.getOwnPropertyDescriptor(globalThis, 'FileReader');
  const imported = {
    inputs: {},
    parameterEnabled: {},
    messages: ['from file'],
  };
  class Reader {
    readAsText() {
      this.onload({ target: { result: JSON.stringify(imported) } });
    }
  }
  Object.defineProperty(globalThis, 'FileReader', {
    configurable: true,
    value: Reader,
  });
  t.after(() => {
    if (original) Object.defineProperty(globalThis, 'FileReader', original);
    else Reflect.deleteProperty(globalThis, 'FileReader');
  });
  const writes = t.mock.fn();
  const local = Object.getOwnPropertyDescriptor(globalThis, 'localStorage');
  Object.defineProperty(globalThis, 'localStorage', {
    configurable: true,
    value: { setItem: writes },
  });
  t.after(() => {
    if (local) Object.defineProperty(globalThis, 'localStorage', local);
    else Reflect.deleteProperty(globalThis, 'localStorage');
  });
  assert.deepEqual(await importConfig({}), imported);
  assert.equal(writes.mock.callCount(), 0);
});
