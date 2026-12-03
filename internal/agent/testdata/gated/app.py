import os
import sys
import time


def handle(action, *args):
    if action == "wait":
        # Returns once the file args[0] exists, so a test decides when the
        # attempt ends.
        print("waiting", flush=True)
        while not os.path.exists(args[0]):
            time.sleep(0.05)
        return "released"
    if action == "flood":
        # Prints args[0] lines of 1023 bytes and creates the file args[2]
        # once args[1] of them are written.
        lines, marked, path = args
        for i in range(lines):
            print(f"{i:08d}" + "x" * 1015)
            if i + 1 == marked:
                sys.stdout.flush()
                open(path, "w").close()
        return lines
    raise ValueError(f"unknown action {action}")
