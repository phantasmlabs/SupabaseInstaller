"""Two mutually exclusive local reconcilers. Restart a failed member without overlap."""
import os, signal, subprocess, sys, time
from pathlib import Path
import fcntl
guard=open('scale-pair.lock','a')
fcntl.flock(guard,fcntl.LOCK_EX|fcntl.LOCK_NB)
Path('scale-pair.pid').write_text(str(os.getpid()))
children=[]
def stop(*_):
    for child in children:
        if child.poll() is None:
            child.terminate()
    for child in children:
        child.wait()
    sys.exit(0)
signal.signal(signal.SIGTERM,stop)
signal.signal(signal.SIGINT,stop)
while True:
    children=[child for child in children if child.poll() is None]
    while len(children)<2:
        children.append(subprocess.Popen([sys.executable,'scale.py']))
    time.sleep(3)
