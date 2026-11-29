import os, sys, signal, json, tty
from pathlib import Path
base=Path(sys.argv[1]); base.mkdir(exist_ok=True)
fd=1
text='需要我跑一下 make validate 看当前仓库是不是绿的，或者深入看某个目标吗？'+' ENGLISH-ABCDEFGHIJ'*2
# Exactly three terminal rows at the original 160 columns. Redraw twice,
# using relative cursor motion as native normal-buffer TUIs do.
block=text+'\r\n'+'Brewed for 15s · done 11:02 AM'+'\r\n'+'input> '
def emit(b):
 with (base/'raw.bin').open('ab') as f: f.write(b)
 os.write(fd,b)
def size():
 s=os.get_terminal_size(fd)
 with (base/'sizes.jsonl').open('a') as f: f.write(json.dumps({'cols':s.columns,'rows':s.lines})+'\n')
def winch(*_):
 size()
 # no unsolicited redraw: the replay fixture must identify interpretation
 # pollution separately from bytes generated in response to a size change.
signal.signal(signal.SIGWINCH,winch); tty.setraw(0); size()
emit((block+'\r\x1b[2A\x1b[J'+block+'\r\x1b[2A\x1b[J'+block).encode())
(base/'ready').touch()
while True:
 b=os.read(0,4096)
 with (base/'input.bin').open('ab') as f: f.write(b)
 if b==b'q': break
 if b==b'a': emit(b'\x1b[?1049h\x1b[H'+('中文 alternate\r\nLEGIT REPEAT\r\nLEGIT REPEAT').encode())
 elif b==b'n': emit(b'\x1b[?1049l')
 elif b==b'p': emit('\r\nLEGAL REPEAT\r\n\r\nLEGAL REPEAT\r\n中文 ENGLISH cursor'.encode())
 else: emit(b)
