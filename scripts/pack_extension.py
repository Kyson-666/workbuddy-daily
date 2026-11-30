"""重建 dumate-extension/dumate-extension.zip（供镜像内置播种与控制台下载）。

用法：python scripts/pack_extension.py
- 内容来自 extension/ 目录，与扩展源码一一对应
- 路径统一用正斜杠：旧包是 Windows 打包工具产物，路径里带反斜杠，
  Linux/macOS 下 unzip 会解出失败或文件名带字面反斜杠
- 压缩方式与旧包一致（ZIP_DEFLATED），改完跑一次本脚本并提交
"""
import os
import sys
import zipfile

ROOT = os.path.dirname(os.path.dirname(os.path.abspath(__file__)))
SRC = os.path.join(ROOT, "extension")
OUT = os.path.join(ROOT, "dumate-extension", "dumate-extension.zip")

FILES = [
    "background.js",
    "identity.js",
    "popup.js",
    "popup.html",
    "manifest.json",
    "icons/icon48.png",
    "icons/icon128.png",
]


def main() -> int:
    for f in FILES:
        path = os.path.join(SRC, *f.split("/"))
        if not os.path.isfile(path):
            print("缺少文件: " + path)
            return 1

    os.makedirs(os.path.dirname(OUT), exist_ok=True)
    with zipfile.ZipFile(OUT, "w", zipfile.ZIP_DEFLATED) as z:
        for f in FILES:
            z.write(os.path.join(SRC, *f.split("/")), f)

    with zipfile.ZipFile(OUT) as z:
        names = z.namelist()
        for n in names:
            if "\\" in n:
                print("zip 内仍有反斜杠路径: " + n)
                return 1
        for f in FILES:
            if z.read(f) != open(os.path.join(SRC, *f.split("/")), "rb").read():
                print("zip 内容与 extension/ 不一致: " + f)
                return 1

    print("已重建 %s（%d 字节）" % (os.path.relpath(OUT, ROOT), os.path.getsize(OUT)))
    print("条目: " + ", ".join(names))
    return 0


if __name__ == "__main__":
    sys.exit(main())