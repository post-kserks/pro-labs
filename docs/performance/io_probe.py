"""Measure ONLY a child launched by this driver. Darwin sys/resource.h, RUSAGE_INFO_V2."""
import ctypes as ct
import os
import subprocess
import sys

lib = ct.CDLL('/usr/lib/libproc.dylib', use_errno=True)
lib.proc_pid_rusage.argtypes = [ct.c_int, ct.c_int, ct.c_void_p]
lib.proc_pid_rusage.restype = ct.c_int

class Info(ct.Structure):
    _fields_ = [('uuid',ct.c_ubyte * 16)] + [(n, ct.c_uint64) for n in
        ('user system idle wakeups pageins wired resident footprint start exit '
         'cu cs ci cw cp ce read written').split()]

def snapshot(proc):
    info = Info()
    if lib.proc_pid_rusage(proc.pid, 2, ct.byref(info)) != 0:
        raise OSError(ct.get_errno(), 'proc_pid_rusage')
    return info

env = dict(os.environ, AUDIT_IO='1')
with subprocess.Popen([sys.argv[1], '-test.run=^TestPerformanceIO$', '-test.v', '-test.timeout=5m'],
       stdin=subprocess.PIPE, stdout=subprocess.PIPE, text=True, env=env) as proc:
    print('stage,read_B,written_B,pageins,resident_B,physical_footprint_B')
    previous = None
    try:
        for line in proc.stdout:
            if not line.startswith('BOUNDARY '):
                print(line, end='', file=sys.stderr)
                continue
            current = snapshot(proc)
            if previous is not None:
                print(line.split()[1], current.read-previous.read, current.written-previous.written,
                      current.pageins-previous.pageins, current.resident, current.footprint, sep=',', flush=True)
            previous = current
            print('continue', file=proc.stdin, flush=True)
    finally:
        proc.stdin.close()
    if proc.wait() or previous is None:
        raise RuntimeError('I/O measurement incomplete')
