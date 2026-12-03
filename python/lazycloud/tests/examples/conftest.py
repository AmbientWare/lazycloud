import sys

collect_ignore_glob = [] if sys.version_info >= (3, 12) else ["test_*.py"]
