const http = require('http');
const n = parseInt(process.argv[2]);
const body = 'x'.repeat(1024);
const srv = http.createServer((req, res) => { res.end(body); });
srv.listen(0, '127.0.0.1', () => {
  const port = srv.address().port;
  let done = 0;
  const one = () => {
    http.get({host: '127.0.0.1', port, agent: false}, (res) => {
      res.on('data', () => {});
      res.on('end', () => {
        if (++done === n) { console.log('requests', n); srv.close(); } else one();
      });
    });
  };
  one();
});
