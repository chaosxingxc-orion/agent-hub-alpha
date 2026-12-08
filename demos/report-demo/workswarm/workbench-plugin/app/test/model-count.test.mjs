import assert from 'node:assert/strict';
import test from 'node:test';
import { build } from 'esbuild';

const built = await build({ entryPoints: ['src/flow/bus-detail.ts'], bundle: true, write: false, format: 'esm' });
const { executionDetailHTML } = await import('data:text/javascript;base64,' + Buffer.from(built.outputFiles[0].text).toString('base64'));

test('annual extract distinguishes missing model observations from recorded counts', () => {
  const node = { id: 'extract', name: '年报资料提取', status: 'unknown', execution: { kind: 'agent_bus' } };
  for (const [remote, expected] of [
    [undefined, '尚无记录'], [{}, '未采集'], [{ model_calls: null }, '未采集'],
    [{ model_calls: 0 }, '0 次（已记录）'], [{ model_calls: 3 }, '3 次（已记录）'],
  ]) {
    assert.ok(executionDetailHTML({ ...node, remote }).includes('<dt>模型调用尝试</dt><dd>' + expected + '</dd>'));
  }
});
