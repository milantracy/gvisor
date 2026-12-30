import os, shutil, sys
d, n = sys.argv[1], int(sys.argv[2])
shutil.rmtree(d, ignore_errors=True)
os.makedirs(d)
data = b"y" * 4096
for i in range(n):
    with open(os.path.join(d, "f%d" % i), "wb") as f:
        f.write(data)
total = 0
for i in range(n):
    p = os.path.join(d, "f%d" % i)
    os.stat(p)
    with open(p, "rb") as f:
        total += len(f.read())
assert len(os.listdir(d)) == n
shutil.rmtree(d)
print("bytes", total)
