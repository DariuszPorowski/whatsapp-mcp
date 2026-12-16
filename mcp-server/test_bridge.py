"""Run via go test: the Go fixture supplies a temporary store and a simulated transport."""

import os
import sys
import unittest
from pathlib import Path
from unittest.mock import patch

import httpx
from mcp import Client, StdioServerParameters

import main


def connect(**env):
    return Client(StdioServerParameters(command=sys.executable, args=["main.py"], env={**os.environ, **env}),
                  read_timeout_seconds=15)


@unittest.skipUnless(os.getenv("WHATSAPP_TEST_FIXTURE") == "1", "requires the isolated Go fixture")
class BridgeTest(unittest.IsolatedAsyncioTestCase):
    async def test_admin_actions(self):
        calls = []

        def handle(request):
            calls.append((request.url.path, request.content))
            return httpx.Response(200, json={"success": True})

        async with httpx.AsyncClient(transport=httpx.MockTransport(handle)) as client:
            with patch.object(main, "client", client):
                await main.set_contact_blocked("15550100001", True)
                await main.update_group_member("12345@g.us", "15550100001", "add")
        self.assertEqual([path for path, _ in calls], ["/api/block", "/api/participant"])
        self.assertIn(b"block", calls[0][1])
        self.assertIn(b"add", calls[1][1])

    async def test_round_trip(self):
        chat = "12345@g.us"
        phone = "15550100001@s.whatsapp.net"
        async with connect() as client:
            async def call(tool, **args):
                response = await client.call_tool(tool, args)
                self.assertFalse(response.is_error, response.content)
                data = response.structured_content
                return data.get("result", data)

            self.assertTrue((await call("status"))["connected"])
            self.assertEqual((await call("search_contacts", query="ZOË"))[0]["jid"], phone)
            self.assertEqual((await call("get_direct_chat_by_contact", sender_phone_number="987654321@lid"))["jid"], phone)
            chats = await call("get_contact_chats", jid=phone)
            self.assertEqual(len(chats), 2)
            self.assertEqual((await call("get_chat", chat_jid=chat))["last_message_id"], "c")
            self.assertEqual(len(await call("list_chats", sort_by="name", include_last_message=False)), 2)
            self.assertIsNone((await call("get_chat", chat_jid=chat, include_last_message=False))["last_message"])
            self.assertTrue((await client.call_tool("list_messages", {"limit": -1})).is_error)
            ambiguous = await client.call_tool("get_message_context", {"message_id": "a"})
            self.assertIn("chat_jid", ambiguous.content[0].text)
            hit, = await call("list_messages", query="ase B", sender_phone_number="+1 555 010 0001")
            self.assertEqual((hit["before"][0]["id"], hit["after"][0]["id"]), ("a", "c"))
            self.assertEqual(hit["sender_name"], "Zoë")
            self.assertEqual(len(await call("list_messages", unread_only=True)), 1)
            self.assertFalse(await call("list_messages", after="2023-11-14T23:13:20+01:00"))
            sent = await call("send_message", recipient=chat, message="@15550100001 hello",
                              mentions=[phone], reply_to_message_id="b")
            latest, = await call("list_messages", chat_jid=chat, limit=1, include_context=False)
            self.assertEqual((latest["id"], latest["quoted_id"], latest["is_from_me"]), (sent["message_id"], "b", True))
            await call("edit_message", chat_jid=chat, message_id=latest["id"], message="Revised")
            self.assertFalse(await call("list_messages", query="hello"))
            self.assertTrue((await call("list_messages", query="vis"))[0]["edited"])
            await call("delete_message", chat_jid=chat, message_id=latest["id"])
            self.assertFalse(await call("list_messages", query="vised"))
            denied = await client.call_tool("delete_message", {"chat_jid": chat, "message_id": "a"})
            self.assertTrue(denied.is_error)
            path = Path(os.environ["WHATSAPP_OUTBOX"]) / "summary.pdf"
            path.write_bytes(b"test PDF")
            doc = await call("send_file", media_path=str(path), recipient=chat, caption="Attached")
            media, = await call("list_messages", query="attached", media_type="document")
            self.assertEqual((media["filename"], media["mime_type"]), ("summary.pdf", "application/pdf"))
            file = await call("download_media", chat_jid=chat, message_id=doc["id"])
            self.assertEqual(Path(file["file_path"]).read_bytes(), path.read_bytes())
            await call("react_to_message", chat_jid=chat, message_id=doc["id"], emoji="👍")
            await call("send_poll", chat_jid=chat, name="When?", options=["Now", "Later"])
            await call("create_event", chat_jid=chat, name="Meeting", start_time="2099-06-03T12:00:00+02:00")
            recent = await call("list_messages", limit=3, include_context=False)
            self.assertEqual([m["kind"] for m in recent], ["event", "poll", "reaction"])
            self.assertIn("2099-06-03T10:00:00Z", recent[0]["content"])
            self.assertEqual(recent[1]["poll_options"], ["Now", "Later"])
            self.assertEqual(recent[2]["quoted_id"], doc["id"])
            forwarded = await call("forward_message", chat_jid=chat, message_id=doc["id"], recipient=phone)
            self.assertEqual((await call("get_chat", chat_jid=phone))["last_message_id"], forwarded["id"])
            self.assertEqual((await call("get_last_interaction", jid=phone))["content"], "Attached")

        async with connect(WHATSAPP_READ_ONLY="1", WHATSAPP_ALLOWED_CHATS=phone) as client:
            self.assertTrue(all(t.annotations.read_only_hint for t in (await client.list_tools()).tools))
            response = await client.call_tool("list_messages", {"include_context": False})
            self.assertEqual([m["chat_jid"] for m in response.structured_content["result"]], [phone, phone])


if __name__ == "__main__":
    unittest.main()
