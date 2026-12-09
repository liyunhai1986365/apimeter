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
import { isTaskPreConsumeLog } from './log.js';

test('classic log costs distinguish estimated submits, fixed prices and terminal adjustments', () => {
  const base = {
    is_task: true,
    request_path: '/api/v3/contents/generations/tasks',
  };
  const cases = [
    [{}, true],
    [{ model_price: -1 }, true],
    [{ model_price: 0 }, false],
    [{ model_price: 0.15 }, false],
    [{ request_path: '/v1/videos', task_cost_state: 'pending' }, true],
    [{ task_cost_state: 'settled' }, false],
    [{ task_cost_state: 'unavailable' }, false],
    [{ task_cost_state: 'pending', pre_consumed_quota: 0 }, false],
    [{ actual_quota: 0 }, false],
  ];
  for (const [overrides, expected] of cases) {
    const other = JSON.stringify({ ...base, ...overrides });
    assert.equal(
      isTaskPreConsumeLog({
        type: 2,
        model_name: 'doubao-seedance-2.0',
        other,
      }),
      expected,
      other,
    );
  }
});
