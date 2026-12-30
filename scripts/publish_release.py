import json
import os
import subprocess
import sys
import urllib.parse
import urllib.request
import urllib.error

def get_github_token():
    p = subprocess.Popen(['git', 'credential', 'fill'], stdin=subprocess.PIPE, stdout=subprocess.PIPE, text=True)
    out, _ = p.communicate('protocol=https\nhost=github.com\n\n')
    token = ''
    for line in out.splitlines():
        if line.startswith('password='):
            token = line.split('=', 1)[1]
            break
    if not token:
        raise RuntimeError("Failed to retrieve GitHub credential from git credential manager.")
    return token

def create_opener():
    # Use local proxy if available, fallback to direct
    try:
        import socket
        s = socket.socket()
        s.settimeout(1)
        s.connect(('127.0.0.1', 20808))
        s.close()
        proxy = urllib.request.ProxyHandler({'http': 'http://127.0.0.1:20808', 'https': 'http://127.0.0.1:20808'})
        return urllib.request.build_opener(proxy)
    except Exception:
        return urllib.request.build_opener()

def cleanup_old_releases_and_tags(opener, token, repo, keep_release_id, keep_tag, repo_dir):
    headers = {
        "Authorization": f"token {token}",
        "User-Agent": "SanTian-Singbox-Uploader",
        "Accept": "application/vnd.github+json",
    }

    # 1. Delete older GitHub Releases (keep only the newly published release)
    try:
        req_rels = urllib.request.Request(
            f"https://api.github.com/repos/{repo}/releases?per_page=100",
            headers=headers,
        )
        with opener.open(req_rels) as resp:
            releases = json.loads(resp.read().decode("utf-8"))
        for r in releases:
            rid = r.get("id")
            rtag = r.get("tag_name", "")
            if rid and rid != keep_release_id:
                print(f"Deleting old GitHub Release {rtag} (ID {rid})...")
                del_req = urllib.request.Request(
                    f"https://api.github.com/repos/{repo}/releases/{rid}",
                    headers=headers,
                    method="DELETE",
                )
                with opener.open(del_req) as del_resp:
                    del_resp.read()
    except Exception as e:
        print(f"Warning: Failed to clean old GitHub Releases: {e}")

    # 2. Delete older remote Git tags on GitHub
    try:
        req_tags = urllib.request.Request(
            f"https://api.github.com/repos/{repo}/git/refs/tags",
            headers=headers,
        )
        with opener.open(req_tags) as resp:
            tag_refs = json.loads(resp.read().decode("utf-8"))
        if isinstance(tag_refs, list):
            for ref_obj in tag_refs:
                ref_name = ref_obj.get("ref", "")
                if not ref_name.startswith("refs/tags/"):
                    continue
                old_tag = ref_name[len("refs/tags/"):]
                if old_tag and old_tag != keep_tag:
                    print(f"Deleting old remote tag {old_tag}...")
                    quoted = urllib.parse.quote(old_tag, safe="")
                    del_tag_req = urllib.request.Request(
                        f"https://api.github.com/repos/{repo}/git/refs/tags/{quoted}",
                        headers=headers,
                        method="DELETE",
                    )
                    with opener.open(del_tag_req) as del_resp:
                        del_resp.read()
    except urllib.error.HTTPError as e:
        if e.code != 404:
            print(f"Warning: Failed to clean old remote tags: HTTP {e.code}")
    except Exception as e:
        print(f"Warning: Failed to clean old remote tags: {e}")

    # 3. Delete older local Git tags
    try:
        out = subprocess.check_output(["git", "tag", "-l"], cwd=repo_dir, text=True)
        old_local_tags = [t.strip() for t in out.splitlines() if t.strip() and t.strip() != keep_tag]
        if old_local_tags:
            subprocess.run(["git", "tag", "-d"] + old_local_tags, cwd=repo_dir, check=False, stdout=subprocess.DEVNULL)
            print(f"Cleaned {len(old_local_tags)} old local Git tag(s), kept {keep_tag}.")
    except Exception as e:
        print(f"Warning: Failed to clean old local tags: {e}")

def main():
    repo = "santian666/santian-singbox"
    repo_dir = os.path.abspath(os.path.join(os.path.dirname(__file__), ".."))
    version_file = os.path.join(repo_dir, "data", "build-version.json")
    with open(version_file, "r", encoding="utf-8-sig") as f:
        ver_data = json.load(f)
    ver = ver_data.get("version", "").strip()
    if not ver:
        raise ValueError("Invalid version in build-version.json")
    tag = f"v{ver}" if not ver.startswith("v") else ver

    token = get_github_token()
    opener = create_opener()

    release_payload = {
        "tag_name": tag,
        "target_commitish": "main",
        "name": f"SanTian-Singbox {tag}",
        "body": "",
        "draft": False,
        "prerelease": False
    }

    print(f"Creating release {tag} for {repo}...")
    req = urllib.request.Request(
        f"https://api.github.com/repos/{repo}/releases",
        data=json.dumps(release_payload).encode("utf-8"),
        headers={
            "Authorization": f"token {token}",
            "User-Agent": "SanTian-Singbox-Uploader",
            "Accept": "application/vnd.github+json",
            "Content-Type": "application/json"
        },
        method="POST"
    )

    rel = None
    try:
        with opener.open(req) as resp:
            rel = json.loads(resp.read().decode("utf-8"))
            print(f"Release created successfully with ID: {rel['id']}")
    except urllib.error.HTTPError as e:
        if e.code == 422:
            print(f"Release {tag} already exists, fetching existing release...")
            req_get = urllib.request.Request(
                f"https://api.github.com/repos/{repo}/releases/tags/{tag}",
                headers={
                    "Authorization": f"token {token}",
                    "User-Agent": "SanTian-Singbox-Uploader",
                    "Accept": "application/vnd.github+json"
                }
            )
            with opener.open(req_get) as resp_get:
                rel = json.loads(resp_get.read().decode("utf-8"))
                print(f"Fetched existing release ID: {rel['id']}")
        else:
            body = e.read().decode("utf-8", errors="replace")
            print(f"HTTP Error {e.code}: {body}")
            sys.exit(1)

    upload_url = rel["upload_url"].split("{")[0]
    assets = rel.get("assets", [])

    # Upload files from dist
    dist_dir = os.path.join(repo_dir, "dist")
    files_to_upload = [
        "SanTian-Singbox.zip",
        "SanTian-Singbox-windows-amd64.zip",
        "SanTian-Singbox-windows-amd64-setup.exe"
    ]
    uploaded_count = 0

    for fname in files_to_upload:
        fpath = os.path.join(dist_dir, fname)
        if not os.path.exists(fpath):
            print(f"Warning: File {fpath} does not exist, skipping.")
            continue

        # Check if already uploaded and delete old asset
        for asset in assets:
            if asset.get("name") == fname:
                del_url = asset.get("url")
                print(f"Deleting existing asset {fname} (ID {asset.get('id')})...")
                del_req = urllib.request.Request(
                    del_url,
                    headers={
                        "Authorization": f"token {token}",
                        "User-Agent": "SanTian-Singbox-Uploader",
                        "Accept": "application/vnd.github+json"
                    },
                    method="DELETE"
                )
                with opener.open(del_req) as del_resp:
                    del_resp.read()

        size = os.path.getsize(fpath)
        print(f"Uploading {fname} ({size / (1024*1024):.2f} MB)...")
        with open(fpath, "rb") as af:
            file_data = af.read()

        content_type = "application/zip" if fname.lower().endswith(".zip") else "application/octet-stream"
        up_req = urllib.request.Request(
            f"{upload_url}?name={fname}",
            data=file_data,
            headers={
                "Authorization": f"token {token}",
                "User-Agent": "SanTian-Singbox-Uploader",
                "Accept": "application/vnd.github+json",
                "Content-Type": content_type,
                "Content-Length": str(size)
            },
            method="POST"
        )
        with opener.open(up_req) as up_resp:
            res = json.loads(up_resp.read().decode("utf-8"))
            print(f"Uploaded {fname} -> {res.get('browser_download_url')}")
            uploaded_count += 1

    if uploaded_count == 0:
        print("Error: No assets were uploaded; skipping old release cleanup.")
        sys.exit(1)

    cleanup_old_releases_and_tags(opener, token, repo, rel["id"], tag, repo_dir)
    print(f"\nAll assets successfully published to GitHub Release {tag} (old releases cleaned)!")

if __name__ == "__main__":
    main()
