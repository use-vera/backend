/* The chat list runs on who last sent or received a message, like any messenger. */

const request = require("supertest");
const app = require("../app");
const { signAccessToken } = require("../utils/jwt");
const { createUser, createEvent, createPaidTicket } = require("./fixtures");

const auth = (user) => `Bearer ${signAccessToken({ userId: String(user._id) })}`;
const HOUR = 60 * 60 * 1000;

const openDm = async (from, to) => {
  const res = await request(app).post("/api/chats/direct").set("Authorization", auth(from)).send({ recipientUserId: String(to._id) });
  expect(res.status).toBeLessThan(300);
  return res.body.data._id;
};

const sendDm = async (from, conversationId, message) => {
  const res = await request(app).post(`/api/chats/direct/${conversationId}/messages`).set("Authorization", auth(from)).send({ message });
  expect(res.status).toBeLessThan(300);
};

const listThreads = async (user) => {
  const res = await request(app).get("/api/chats/threads").set("Authorization", auth(user));
  expect(res.status).toBe(200);
  return res.body.data.items;
};

describe("chat thread order", () => {
  test("the latest sent or received message comes first", async () => {
    const me = await createUser();
    const ada = await createUser();
    const bola = await createUser();
    const withAda = await openDm(me, ada);
    const withBola = await openDm(me, bola);

    await sendDm(me, withAda, "sent by me");
    await sendDm(me, withBola, "sent by me too");
    expect((await listThreads(me)).map((t) => t.conversationId).slice(0, 2)).toEqual([withBola, withAda]);

    await sendDm(ada, withAda, "a reply moves this up");
    expect((await listThreads(me)).map((t) => t.conversationId).slice(0, 2)).toEqual([withAda, withBola]);
  });

  test("a silent event chat with a future date stays below real conversations", async () => {
    const me = await createUser();
    const ada = await createUser();
    const host = await createUser();
    const event = await createEvent({
      organizerUserId: host._id,
      startsAt: new Date(Date.now() + 240 * HOUR),
      endsAt: new Date(Date.now() + 244 * HOUR),
    });
    await createPaidTicket({ event, buyerUserId: me._id });
    const withAda = await openDm(me, ada);
    await sendDm(ada, withAda, "hello");

    const threads = await listThreads(me);
    expect(threads[0].conversationId).toBe(withAda);
    const silent = threads.find((t) => t.eventId === String(event._id));
    expect(silent.lastMessageAt).toBeNull();
  });
});
