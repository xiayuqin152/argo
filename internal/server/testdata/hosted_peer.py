"""Real socket peer below nested private CLI processes; no external effects."""
import json
from pathlib import Path
import socket
import sys
import time

sock, inputs, output = sys.argv[1:]
try:
    deadline = time.monotonic() + 20
    while not Path(inputs).exists():
        assert time.monotonic() < deadline, "fixture identity not ready"
        time.sleep(.01)
    spec = json.loads(Path(inputs).read_text())

    def call(method, params=None):
        with socket.socket(socket.AF_UNIX) as conn:
            conn.settimeout(20)
            conn.connect(sock)
            with conn.makefile('rwb') as stream:
                stream.write((json.dumps({'id': 1, 'method': method, 'params': params}) + '\n').encode())
                stream.flush()
                answer = json.loads(stream.readline())
                assert not answer.get('error'), answer
                return answer['result']

    contexts = [call('cli.context') for _ in range(24)]
    observed = [(c.get('external', {}).get('engine'), c.get('external', {}).get('session')) for c in contexts]
    assert all(c == ('codex', spec['id']) for c in observed), 'nearest CLI not stable: ' + repr(observed)
    expected = contexts[-1]['external'].get('expected', spec['expected'])
    def request(method, path, body=None):
        p = {'method': method, 'path': path}
        if body is not None:
            p['body'] = body
        return call('cli.request', p)

    body = {'text': 'private nested wake', 'notBefore': spec['notBefore'], 'expected': expected}
    result = request('POST', spec['path'], body)
    assert result['status'] == 200, result
    item = result['body']
    assert item['origin']['pid'] == spec['pid'] and item['origin']['engine'] == 'codex', item
    wrong = {**body, 'expected': spec['outerExpected']}
    refused = request('POST', spec['path'], wrong)
    assert refused['status'] == 409, refused
    refused = request('POST', spec['outerPath'], {**body, 'expected': spec['outerExpected']})
    assert refused['status'] == 403, refused
    cancelled = request('DELETE', spec['path'].replace('/wakes?', '/wakes/' + item['id'] + '?'))
    assert cancelled['status'] == 200, cancelled
    Path(output).write_text(json.dumps({'ok': True, 'observed': observed, 'pid': item['origin']['pid']}))
except BaseException as error:
    Path(output).write_text(json.dumps({'ok': False, 'error': str(error)}))
    raise
