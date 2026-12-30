import sys, urllib.request
url, n = sys.argv[1], int(sys.argv[2])
total = 0
for _ in range(n):
    with urllib.request.urlopen(url) as r:
        while True:
            b = r.read(1 << 16)
            if not b:
                break
            total += len(b)
print("bytes", total)
