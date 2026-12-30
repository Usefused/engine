import assert from 'node:assert/strict';
import test from 'node:test';
import {appExecutionURL} from './app-execution-url.ts';

// Unified runtime endpoint preserves configured HTTP(S) base paths and rejects unsafe origins.
test('execution endpoint uses configured Engine URL and the unified v1 execute path',()=>{
 assert.equal(appExecutionURL('https://engine.example/base/'),'https://engine.example/base/v1/execute');
 assert.equal(appExecutionURL(),'/v1/execute');
 for(const origin of ['javascript:alert(1)','https://user:secret@engine.example','https://engine.example?token=private','https://engine.example#fragment']){
  assert.equal(appExecutionURL(origin),'/v1/execute');
 }
});
