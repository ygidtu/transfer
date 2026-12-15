#!/usr/bin/env python3
"""Minimal FTP server for transfer_testenv, backed by pyftpdlib.

Deployed and launched by scripts/deploy_transfer_env.py; run manually as:
    python3 ftp_server.py --root <files dir> --port 2121 --user test --password test
Requires: pip install --user pyftpdlib   (deploy script attempts this automatically)
"""

import argparse
import os
import sys


def main():
    ap = argparse.ArgumentParser(description=__doc__)
    ap.add_argument("--root", required=True)
    ap.add_argument("--port", type=int, default=2121)
    ap.add_argument("--user", default="test")
    ap.add_argument("--password", default="test")
    args = ap.parse_args()

    try:
        from pyftpdlib.authorizers import DummyAuthorizer
        from pyftpdlib.handlers import FTPHandler
        from pyftpdlib.servers import FTPServer
    except ImportError:
        print("pyftpdlib missing; install with: python3 -m pip install --user pyftpdlib", file=sys.stderr)
        return 2

    os.makedirs(args.root, exist_ok=True)
    authorizer = DummyAuthorizer()
    # read+write so upload-direction tests work too (fresh dirs allowed for staging areas)
    authorizer.add_user(args.user, args.password, args.root, perm="elradfmwMT")

    handler = FTPHandler
    handler.authorizer = authorizer
    handler.banner = "transfer_testenv ftp ready"

    server = FTPServer(("0.0.0.0", args.port), handler)
    print(f"ftp serving {args.root} on :{args.port}", flush=True)
    try:
        server.serve_forever()
    except KeyboardInterrupt:
        pass
    return 0


if __name__ == "__main__":
    sys.exit(main())
