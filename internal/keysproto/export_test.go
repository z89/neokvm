package keysproto

// Enqueue queues a request without waiting, so a test can build up the
// queue in a known order while another request is in flight.
func (c *Client) Enqueue(req Request) (func() (Reply, error), error) {
	e, err := c.enqueue(req, false)
	if err != nil {
		return nil, err
	}
	return func() (Reply, error) {
		<-e.done
		return e.reply, e.err
	}, nil
}

// QueueLen is the number of requests waiting behind the one in flight.
func (c *Client) QueueLen() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.queue)
}
