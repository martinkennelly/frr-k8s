#!/usr/bin/env python3
"""Coalesce adjacent repeated FRR configuration contexts.

frr-reload.py emits one context block per added line, re-entering the same
`router bgp ... vrf` context hundreds of times. FRR applies that very slowly.
This merges adjacent blocks with the same context path, preserving command
order and context-only blocks. It never reorders across different contexts.
"""

import sys

# FRR accepts these as context terminators. frr-reload.py currently emits
# "exit", but accept the explicit variants so a future template change cannot
# make the coalescer nest or reorder commands incorrectly.
TERMINATORS = {"exit", "exit-address-family", "exit-vrf"}


class Node:
    __slots__ = ("text", "children", "context")

    def __init__(self, text):
        self.text = text
        self.children = []
        self.context = False


def parse(lines):
    roots = []
    stack = []
    for raw in lines:
        text = raw.strip()
        if not text:
            continue
        depth = len(raw) - len(raw.lstrip(" "))
        if text in TERMINATORS:
            while stack and stack[-1][0] > depth:
                stack.pop()
            if stack and stack[-1][0] == depth:
                stack[-1][1].context = True
                stack.pop()
            elif text != "exit":
                node = Node(text)
                if stack:
                    stack[-1][1].children.append(node)
                else:
                    roots.append(node)
            continue
        while stack and stack[-1][0] >= depth:
            stack.pop()
        node = Node(text)
        if stack:
            stack[-1][1].children.append(node)
        else:
            roots.append(node)
        stack.append([depth, node])
    return roots


def coalesce(nodes):
    merged = []
    for node in nodes:
        if (
            merged
            and node.context
            and merged[-1].context
            and merged[-1].text == node.text
        ):
            merged[-1].children.extend(node.children)
        else:
            merged.append(node)
    for node in merged:
        if node.children:
            node.children = coalesce(node.children)
    return merged


def emit(nodes, depth=0, out=None):
    if out is None:
        out = []
    for node in nodes:
        out.append(" " * depth + node.text)
        if node.children or node.context:
            emit(node.children, depth + 1, out)
            out.append(" " * depth + "exit")
    return out


def coalesce_text(text):
    return "\n".join(emit(coalesce(parse(text.splitlines())))) + "\n"


def main():
    if len(sys.argv) != 3:
        sys.stderr.write("usage: frr-coalesce.py INPUT OUTPUT\n")
        return 2
    with open(sys.argv[1]) as src:
        result = coalesce_text(src.read())
    with open(sys.argv[2], "w") as dst:
        dst.write(result)
    return 0


if __name__ == "__main__":
    sys.exit(main())
