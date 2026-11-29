// node --test web/dev/test/ - the address dropdown's page-side helpers.
// Candidate matching/ordering is a shell concern now (D47/F6) and is tested in
// mac/Tests/LoomKitTests/BrowserAddressSuggestTests.swift.
import test from 'node:test';
import assert from 'node:assert/strict';
import { domainOf, MAX_SUGGESTIONS } from '../../js/browser-addr-model.js';

test('the dropdown never asks for more than 8 rows', () => {
  assert.equal(MAX_SUGGESTIONS, 8);
});

test('domainOf shows the host, or nothing for text that is not a URL', () => {
  assert.equal(domainOf('https://console.example.com/a?x=1'), 'console.example.com');
  assert.equal(domainOf('http://127.0.0.1:3430/'), '127.0.0.1:3430');
  assert.equal(domainOf('not a url'), '');
  assert.equal(domainOf(''), '');
});
