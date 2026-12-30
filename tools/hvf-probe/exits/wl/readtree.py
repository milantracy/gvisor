import os, sys
files = total = 0
for root, dirs, names in os.walk(sys.argv[1]):
    for n in names:
        p = os.path.join(root, n)
        if os.path.isfile(p) and not os.path.islink(p):
            with open(p, "rb") as f:
                total += len(f.read())
            files += 1
print("files", files, "bytes", total)
