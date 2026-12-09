"""How the relay of the SDK tests counts connections.

A test of the async client reads ``relay.most`` to see that the client keeps
to its limit of connections. The count is exact only if a connection the
client closed stops counting at once, because a client closes a connection
and opens the next one in the same breath. The relay reads the end of a
closed connection some steps later, after it closed its own half of it.
"""

import os
import socket
import sys
import time
import unittest

sys.path.insert(0, os.path.dirname(__file__))

from relay import Relay


def accepted(relay, n, within=10.0):
    """How many connections the relay accepted, once it accepted ``n`` of them."""
    deadline = time.monotonic() + within
    while relay.accepted < n and time.monotonic() < deadline:
        time.sleep(0.01)
    return relay.accepted


class TestTheCount(unittest.TestCase):
    """The relay needs no daemon here: it relays to a socket that listens and
    reads nothing, because these tests send no request."""

    def setUp(self):
        nowhere = socket.socket()
        nowhere.bind(("127.0.0.1", 0))
        nowhere.listen(8)
        self.addCleanup(nowhere.close)
        self.relay = Relay(self, target="http://127.0.0.1:%d" % nowhere.getsockname()[1])

    def connect(self):
        sock = socket.create_connection(("127.0.0.1", self.relay.port))
        self.addCleanup(sock.close)
        return sock

    def test_a_connection_the_client_closed_does_not_count(self):
        first = self.connect()
        self.assertEqual(accepted(self.relay, 1), 1)
        with self.relay.held():
            first.close()
            self.connect()
        self.assertEqual(accepted(self.relay, 2), 2)
        self.assertEqual(self.relay.most, 1)

    def test_connections_the_client_keeps_do_count(self):
        self.connect()
        self.assertEqual(accepted(self.relay, 1), 1)
        with self.relay.held():
            self.connect()
        self.assertEqual(accepted(self.relay, 2), 2)
        self.assertEqual(self.relay.most, 2)


if __name__ == "__main__":
    unittest.main()
