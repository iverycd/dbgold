package com.dbgold.oscar;

import java.io.BufferedInputStream;
import java.io.BufferedOutputStream;
import java.io.ByteArrayInputStream;
import java.io.ByteArrayOutputStream;
import java.io.DataInputStream;
import java.io.DataOutputStream;
import java.io.EOFException;
import java.io.IOException;
import java.io.StringReader;
import java.io.InputStream;
import java.io.InputStreamReader;
import java.io.OutputStream;
import java.io.Reader;
import java.math.BigDecimal;
import java.nio.charset.StandardCharsets;
import java.nio.charset.CodingErrorAction;
import java.nio.CharBuffer;
import java.nio.ByteBuffer;
import java.nio.file.Files;
import java.nio.file.Path;
import java.nio.file.Paths;
import java.sql.BatchUpdateException;
import java.sql.Connection;
import java.sql.DatabaseMetaData;
import java.sql.DriverManager;
import java.sql.ParameterMetaData;
import java.sql.PreparedStatement;
import java.sql.ResultSet;
import java.sql.ResultSetMetaData;
import java.sql.Types;
import java.sql.SQLException;
import java.sql.SQLFeatureNotSupportedException;
import java.sql.Statement;
import java.sql.Timestamp;
import java.util.ArrayDeque;
import java.util.ArrayList;
import java.util.Collections;
import java.util.Comparator;
import java.util.HashSet;
import java.util.IdentityHashMap;
import java.util.List;
import java.util.Map;
import java.util.Set;
import java.util.Properties;
import java.util.concurrent.ConcurrentHashMap;
import java.util.concurrent.ExecutorService;
import java.util.concurrent.Executors;
import java.util.concurrent.Future;
import java.util.concurrent.FutureTask;
import java.util.concurrent.atomic.AtomicLong;

/**
 * A deliberately dependency-free JDBC bridge. Standard output is reserved for
 * framed protocol messages; diagnostics go to standard error.
 */
public final class BridgeMain {
    private static final int VERSION = 3;
    private static final int RESPONSE = 0x80;
    private static final int MAX_FRAME = 64 * 1024 * 1024;

    private static final int HELLO = 1;
    private static final int OPEN_SESSION = 2;
    private static final int PING = 3;
    private static final int LIST_SCHEMAS = 4;
    private static final int EXEC = 5;
    private static final int QUERY_INT64 = 6;
    private static final int BATCH_BEGIN = 7;
    private static final int BATCH_ADD = 8;
    private static final int BATCH_COMMIT = 9;
    private static final int BATCH_ABORT = 10;
    private static final int CLOSE_SESSION = 11;
    private static final int CANCEL = 12;
    private static final int SHUTDOWN = 13;
    private static final int DESCRIBE_TABLE = 14;
    private static final int CURSOR_OPEN = 15;
    private static final int CURSOR_FETCH = 16;
    private static final int CURSOR_CLOSE = 17;
    private static final int LOB_BEGIN = 18;
    private static final int LOB_CHUNK = 19;
    private static final int LOB_END = 20;
    private static final int BOUND_CURSOR_OPEN = 21;
    private static final int MIGRATION_COLUMNS = 22;
    private static final int MIGRATION_CURSOR_FETCH = 23;
    private static final int OSCAR_DAMENG_CURSOR_OPEN = 24;

    // Additive version-3 operations. Older clients continue to use pooled migration sessions.
    private static final int WORKSHEET_OPEN = 25, WORKSHEET_EXECUTE = 26, WORKSHEET_FETCH = 27,
            WORKSHEET_NEXT = 28, WORKSHEET_FINISH = 29, WORKSHEET_TX = 30, WORKSHEET_CLOSE = 31;

    private static final int NULL = 0;
    private static final int BOOL = 1;
    private static final int INT64 = 2;
    private static final int UINT64 = 3;
    private static final int FLOAT64 = 4;
    private static final int DECIMAL = 5;
    private static final int STRING = 6;
    private static final int BYTES = 7;
    private static final int DATE = 8;
    private static final int TIME = 9;
    private static final int TIMESTAMP = 10;
    private static final int LOB_REF = 11;
    private static final int LOB_TEXT = 1;
    private static final int LOB_BINARY = 2;
    private static final int MAX_LOB_CHUNK = 1024 * 1024;

    private final DataInputStream input = new DataInputStream(new BufferedInputStream(System.in));
    private final DataOutputStream output = new DataOutputStream(new BufferedOutputStream(System.out));
    private final Object outputLock = new Object();
    private final ExecutorService workers = Executors.newCachedThreadPool();
    private final Map<Long, Future<?>> requests = new ConcurrentHashMap<Long, Future<?>>();
    private final Map<Long, Statement> activeStatements = new ConcurrentHashMap<Long, Statement>();
    private final Map<Long, Batch> activeBatches = new ConcurrentHashMap<Long, Batch>();
    private final Map<Long, Session> sessions = new ConcurrentHashMap<Long, Session>();
    private final Map<Long, Batch> batches = new ConcurrentHashMap<Long, Batch>();
    private final Map<Long, Cursor> cursors = new ConcurrentHashMap<Long, Cursor>();
    private final Map<Long, Cursor> activeCursors = new ConcurrentHashMap<Long, Cursor>();
    private final Map<Long, Worksheet> worksheets = new ConcurrentHashMap<Long, Worksheet>();
    private final AtomicLong nextCursor = new AtomicLong(1);
    private final AtomicLong nextSession = new AtomicLong(1);
    private final AtomicLong nextBatch = new AtomicLong(1);
    private volatile boolean running = true;

    public static void main(String[] args) {
        try {
            Class.forName("com.oscar.Driver");
            new BridgeMain().run();
        } catch (Throwable error) {
            System.err.println("Oscar JDBC bridge startup failed: " + safeMessage(error));
            System.exit(2);
        }
    }

    private void run() throws IOException {
        while (running) {
            final byte[] frame;
            try {
                int length = input.readInt();
                if (length <= 0 || length > MAX_FRAME) {
                    throw new IOException("invalid request frame size " + length);
                }
                frame = new byte[length];
                input.readFully(frame);
            } catch (EOFException eof) {
                break;
            }
            final DataInputStream body = new DataInputStream(new ByteArrayInputStream(frame));
            int version = body.readUnsignedByte();
            final int op = body.readUnsignedByte();
            final long requestId = body.readLong();
            if (version != VERSION) {
                writeError(requestId, "", 0, "Oscar bridge protocol version mismatch; update dbgold and bridge JAR together");
                continue;
            }
            if (op == CANCEL) {
                cancelRequest(body.readLong());
                writeSuccess(requestId, null);
                continue;
            }
            if (op == SHUTDOWN) {
                closeEverything();
                writeSuccess(requestId, null);
                running = false;
                continue;
            }
			FutureTask<Void> future = new FutureTask<Void>(new Runnable() {
                @Override public void run() {
                    try {
                        handle(requestId, op, body);
                    } finally {
                        requests.remove(requestId);
                    }
                }
			}, null);
            requests.put(requestId, future);
			workers.execute(future);
        }
        closeEverything();
    }

    private void handle(long requestId, int op, DataInputStream body) {
        try {
            switch (op) {
                case HELLO:
                    writeSuccess(requestId, new BodyWriter() {
                        @Override public void write(DataOutputStream out) throws IOException {
                            writeString(out, "com.oscar.Driver");
							writeString(out, driverVersion());
                        }
                    });
                    return;
                case OPEN_SESSION:
                    openSession(requestId, body);
                    return;
                case PING:
                    ping(requestId, body.readLong());
                    return;
                case LIST_SCHEMAS:
                    listSchemas(requestId, body.readLong());
                    return;
                case EXEC:
                    execute(requestId, body.readLong(), readString(body));
                    return;
                case QUERY_INT64:
                    queryInt64(requestId, body.readLong(), readString(body));
                    return;
                case BATCH_BEGIN:
                    beginBatch(requestId, body.readLong(), readString(body));
                    return;
                case BATCH_ADD:
                    addBatch(requestId, body.readLong(), body);
                    return;
                case BATCH_COMMIT:
                    commitBatch(requestId, body.readLong());
                    return;
                case BATCH_ABORT:
                    abortBatch(requestId, body.readLong());
                    return;
                case LOB_BEGIN:
                    beginLOB(requestId, body.readLong(), body);
                    return;
                case LOB_CHUNK:
                    appendLOB(requestId, body.readLong(), body);
                    return;
                case LOB_END:
                    finishLOB(requestId, body.readLong(), body.readLong());
                    return;
                case DESCRIBE_TABLE:
                    describeTable(requestId, body.readLong(), readString(body), readString(body));
                    return;
                case CURSOR_OPEN:
                    openCursor(requestId, body.readLong(), readString(body), null, null);
                    return;
                case OSCAR_DAMENG_CURSOR_OPEN:
                    openOscarDamengCursor(requestId, body);
                    return;
                case BOUND_CURSOR_OPEN:
                    openBoundCursor(requestId, body);
                    return;
                case MIGRATION_COLUMNS:
                    migrationColumns(requestId, body.readLong(), readString(body), readString(body));
                    return;
                case CURSOR_FETCH:
                    fetchCursor(requestId, body.readLong(), body.readInt(), body.readInt());
                    return;
                case MIGRATION_CURSOR_FETCH:
                    fetchMigrationCursor(requestId, body.readLong(), body.readInt(), body.readInt());
                    return;
                case CURSOR_CLOSE:
                    closeCursor(body.readLong());
                    writeSuccess(requestId, null);
                    return;
                case WORKSHEET_OPEN:
                    openWorksheet(requestId, body);
                    return;
                case WORKSHEET_EXECUTE: case WORKSHEET_FETCH: case WORKSHEET_NEXT:
                case WORKSHEET_FINISH: case WORKSHEET_TX:
                    worksheetOperation(requestId, op, body);
                    return;
                case WORKSHEET_CLOSE:
                    closeWorksheet(body.readLong());
                    writeSuccess(requestId, null);
                    return;
                case CLOSE_SESSION:
                    closeSession(requestId, body.readLong());
                    return;
                default:
                    throw new IOException("unsupported operation " + op);
            }
        } catch (Throwable error) {
            writeThrowable(requestId, error);
        }
    }

    private void openSession(final long requestId, DataInputStream body) throws Exception {
        String url = readString(body);
        String username = readString(body);
        String password = readString(body);
        String schema = readString(body);
        int maxOpen = body.readInt();
        int maxIdle = body.readInt();
        long lifetimeMs = body.readLong();
        int loginTimeoutMs = body.readInt();
        int socketTimeoutMs = body.readInt();
        long id = nextSession.getAndIncrement();
        Session session = new Session(url, username, password, schema, maxOpen, maxIdle,
                lifetimeMs, loginTimeoutMs, socketTimeoutMs);
		try {
			session.pool.test();
		} catch (Throwable error) {
			session.pool.close();
			throw error;
		}
        sessions.put(id, session);
        final long sessionId = id;
        writeSuccess(requestId, new BodyWriter() {
            @Override public void write(DataOutputStream out) throws IOException { out.writeLong(sessionId); }
        });
    }

    private Session session(long id) throws SQLException {
        Session result = sessions.get(id);
        if (result == null) throw new SQLException("Oscar JDBC session is closed", "08003");
        return result;
    }

    private void ping(long requestId, long sessionId) throws Exception {
        session(sessionId).pool.test();
        writeSuccess(requestId, null);
    }

    private void listSchemas(long requestId, long sessionId) throws Exception {
        Session s = session(sessionId);
        PooledConnection holder = s.pool.acquire();
        List<String> names = new ArrayList<String>();
        try {
            DatabaseMetaData metadata = holder.connection.getMetaData();
            ResultSet rows = metadata.getSchemas();
            try {
                while (rows.next()) {
                    String name = rows.getString("TABLE_SCHEM");
                    if (name != null && !name.isEmpty()) names.add(name);
                }
            } finally {
                rows.close();
            }
        } finally {
            s.pool.release(holder);
        }
        Collections.sort(names);
        final List<String> result = names;
        writeSuccess(requestId, new BodyWriter() {
            @Override public void write(DataOutputStream out) throws IOException {
                out.writeInt(result.size());
                for (String name : result) writeString(out, name);
            }
        });
    }

    private void execute(long requestId, long sessionId, String sql) throws Exception {
        Session s = session(sessionId);
        PooledConnection holder = s.pool.acquire();
        Statement statement = null;
        try {
            statement = holder.connection.createStatement();
            activeStatements.put(requestId, statement);
            statement.execute(sql);
        } finally {
            activeStatements.remove(requestId);
            closeQuietly(statement);
            s.pool.release(holder);
        }
        writeSuccess(requestId, null);
    }

    private void queryInt64(final long requestId, long sessionId, String sql) throws Exception {
        Session s = session(sessionId);
        PooledConnection holder = s.pool.acquire();
        Statement statement = null;
        ResultSet rows = null;
        long value;
        try {
            statement = holder.connection.createStatement();
            activeStatements.put(requestId, statement);
            rows = statement.executeQuery(sql);
            if (!rows.next()) throw new SQLException("query returned no rows");
            value = rows.getLong(1);
        } finally {
            activeStatements.remove(requestId);
            closeQuietly(rows);
            closeQuietly(statement);
            s.pool.release(holder);
        }
        final long result = value;
        writeSuccess(requestId, new BodyWriter() {
            @Override public void write(DataOutputStream out) throws IOException { out.writeLong(result); }
        });
    }

    private static String metadataPattern(DatabaseMetaData meta, String name) throws SQLException {
        String escape = meta.getSearchStringEscape();
        if (escape == null || escape.isEmpty()) return name;
        return name.replace(escape, escape + escape).replace("%", escape + "%").replace("_", escape + "_");
    }

    private void describeTable(final long requestId, long sessionId, String schema, String table) throws Exception {
        Session s = session(sessionId);
        PooledConnection holder = s.pool.acquire();
        final List<ColumnDescription> columns = new ArrayList<ColumnDescription>();
        final List<PrimaryColumn> keys = new ArrayList<PrimaryColumn>();
        try {
            DatabaseMetaData meta = holder.connection.getMetaData();
            if (schema == null || schema.isEmpty()) schema = holder.connection.getSchema();
            if (schema == null || schema.isEmpty()) throw new SQLException("cannot resolve validation schema");
            ResultSet rows = meta.getColumns(null, metadataPattern(meta, schema), metadataPattern(meta, table), null);
            try {
                while (rows.next()) {
                    if (!schema.equals(rows.getString("TABLE_SCHEM")) || !table.equals(rows.getString("TABLE_NAME"))) continue;
                    columns.add(new ColumnDescription(rows.getString("COLUMN_NAME"), rows.getString("TYPE_NAME"),
                            rows.getInt("DATA_TYPE"), rows.getLong("COLUMN_SIZE"), rows.getLong("DECIMAL_DIGITS"), rows.getInt("ORDINAL_POSITION")));
                }
            } finally { rows.close(); }
            rows = meta.getPrimaryKeys(null, schema, table);
            try { while (rows.next()) keys.add(new PrimaryColumn(rows.getString("COLUMN_NAME"), rows.getInt("KEY_SEQ"))); }
            finally { rows.close(); }
        } finally { s.pool.release(holder); }
        Collections.sort(columns, new Comparator<ColumnDescription>() { public int compare(ColumnDescription a, ColumnDescription b) { return Integer.compare(a.ordinal, b.ordinal); } });
        Collections.sort(keys, new Comparator<PrimaryColumn>() { public int compare(PrimaryColumn a, PrimaryColumn b) { return Integer.compare(a.ordinal, b.ordinal); } });
        if (columns.isEmpty()) throw new SQLException("validation table has no visible columns");
        writeSuccess(requestId, new BodyWriter() { public void write(DataOutputStream out) throws IOException {
            out.writeInt(columns.size());
            for (ColumnDescription c : columns) { writeString(out,c.name); writeString(out,c.type); out.writeInt(c.sqlType); out.writeLong(c.size); out.writeLong(c.scale); out.writeLong(c.size); }
            out.writeInt(keys.size()); for (PrimaryColumn key : keys) writeString(out,key.name);
        }});
    }

    private void migrationColumns(long requestId, long sessionId, String schema, String table) throws Exception {
        Session s = session(sessionId);
        PooledConnection holder = s.pool.acquire();
        final ByteArrayOutputStream payload = new ByteArrayOutputStream();
        DataOutputStream out = new DataOutputStream(payload);
        int count = 0;
        try {
            DatabaseMetaData metadata = holder.connection.getMetaData();
            try (ResultSet rows = metadata.getColumns(null, metadataPattern(metadata, schema), metadataPattern(metadata, table), null)) {
                while (rows.next()) {
                    if (!schema.equals(rows.getString("TABLE_SCHEM")) || !table.equals(rows.getString("TABLE_NAME"))) continue;
                    if (++count > 65536) throw new SQLException("Oscar migration column count exceeds bridge limit");
                    for (String field : new String[]{"COLUMN_NAME", "TYPE_NAME", "IS_AUTOINCREMENT", "IS_GENERATEDCOLUMN", "REMARKS"}) {
                        String value = rows.getString(field);
                        writeValidationText(out, value == null ? "" : value);
                    }
                    out.writeLong(rows.getLong("COLUMN_SIZE"));
                    long scale = rows.getLong("DECIMAL_DIGITS");
                    out.writeLong(rows.wasNull() ? -1 : scale);
                    out.writeLong(rows.getLong("CHAR_OCTET_LENGTH"));
                    out.writeLong(rows.getLong("ORDINAL_POSITION"));
                    out.writeInt(rows.getInt("DATA_TYPE"));
                    int nullable = rows.getInt("NULLABLE");
                    if (rows.wasNull() || nullable == DatabaseMetaData.columnNullableUnknown) {
                        throw new SQLException("Oscar migration column nullability is unknown");
                    }
                    out.writeBoolean(nullable == DatabaseMetaData.columnNullable);
                    String defaultValue = rows.getString("COLUMN_DEF");
                    out.writeBoolean(defaultValue != null);
                    if (defaultValue != null) writeValidationText(out, defaultValue);
                    if (payload.size() > MAX_FRAME - 1024) throw new SQLException("Oscar migration metadata exceeds bridge limit");
                }
            }
        } finally {
            s.pool.release(holder);
        }
        if (count == 0) throw new SQLException("Oscar table has no visible migration columns");
        final int columns = count;
        writeSuccess(requestId, new BodyWriter() {
            public void write(DataOutputStream response) throws IOException {
                response.writeInt(columns);
                payload.writeTo(response);
            }
        });
    }

    private void openBoundCursor(long requestId, DataInputStream body) throws Exception {
        long sessionId = body.readLong();
        String sql = readString(body);
        int count = body.readInt();
        if (count < 0 || count > 256) throw new SQLException("too many Oscar cursor parameters");
        String[] args = new String[count];
        for (int i = 0; i < count; i++) args[i] = readString(body);
        openCursor(requestId, sessionId, sql, args, null);
    }

    private void openOscarDamengCursor(long requestId, DataInputStream body) throws Exception {
        long sessionId = body.readLong();
        String sql = readString(body);
        int count = body.readInt();
        if (count <= 0 || count > 65536) throw new SQLException("invalid Oscar text cursor column count");
        Set<Integer> columns = new HashSet<Integer>();
        for (int i = 0; i < count; i++) {
            int column = body.readInt();
            if (column < 0 || column >= 65536 || !columns.add(column)) {
                throw new SQLException("invalid or duplicate Oscar text cursor column");
            }
        }
        openCursor(requestId, sessionId, sql, null, columns);
    }

    private void openCursor(final long requestId, long sessionId, String sql, String[] args, Set<Integer> textColumns) throws Exception {
        Session s = session(sessionId);
        PooledConnection holder = s.pool.acquire();
        Statement statement = null;
        ResultSet rows = null;
        Cursor owned = null;
        try {
            if (args == null) {
                statement = holder.connection.createStatement(ResultSet.TYPE_FORWARD_ONLY, ResultSet.CONCUR_READ_ONLY);
            } else {
                PreparedStatement prepared = holder.connection.prepareStatement(sql, ResultSet.TYPE_FORWARD_ONLY, ResultSet.CONCUR_READ_ONLY);
                statement = prepared;
                for (int i = 0; i < args.length; i++) prepared.setString(i + 1, args[i]);
            }
            statement.setFetchSize(128);
            activeStatements.put(requestId, statement);
            rows = args == null ? statement.executeQuery(sql) : ((PreparedStatement) statement).executeQuery();
            if (Thread.currentThread().isInterrupted()) throw new SQLException("validation cursor cancelled");
            final long id = nextCursor.getAndIncrement();
            Cursor cursor = new Cursor(id, requestId, s, holder, statement, rows, textColumns);
            owned = cursor;
            cursors.put(id,cursor);
            if (Thread.currentThread().isInterrupted()) throw new SQLException("validation cursor cancelled");
            writeSuccess(requestId, new BodyWriter() { public void write(DataOutputStream out) throws IOException { out.writeLong(id); }});
        } catch (Throwable error) {
            if (owned != null) closeCursor(owned.id);
            else { closeQuietly(rows); closeQuietly(statement); s.pool.discard(holder); }
            throw error;
        } finally { activeStatements.remove(requestId); }
    }

    private static byte[] readBoundedBytes(InputStream input, int limit) throws Exception {
        if (input == null) return null;
        try {
            ByteArrayOutputStream out = new ByteArrayOutputStream(); byte[] b = new byte[8192]; int n;
            while ((n=input.read(b)) >= 0) { if (out.size() + n > limit) throw new SQLException("Oscar JDBC binary value exceeds the " + limit + " byte cursor row budget"); out.write(b,0,n); }
            return out.toByteArray();
        } finally { input.close(); }
    }
    private static byte[] validationUTF8(String value) throws Exception {
        ByteBuffer encoded=StandardCharsets.UTF_8.newEncoder().onMalformedInput(CodingErrorAction.REPORT).onUnmappableCharacter(CodingErrorAction.REPORT).encode(CharBuffer.wrap(value));
        byte[] bytes=new byte[encoded.remaining()];encoded.get(bytes);return bytes;
    }
    private static void writeValidationText(DataOutputStream out,String value)throws Exception {
        byte[] bytes=validationUTF8(value);out.writeInt(bytes.length);out.write(bytes);
    }
    private static String readBoundedText(Reader input, int limit) throws Exception {
        if (input == null) return null;
        try {
            StringBuilder out = new StringBuilder(); char[] b = new char[4096]; int n;
            while ((n=input.read(b)) >= 0) { if (out.length() + n > limit) throw new SQLException("Oscar JDBC text value exceeds the " + limit + " byte cursor row budget"); out.append(b,0,n); }
            String value=out.toString(); if(validationUTF8(value).length > limit) throw new SQLException("Oscar JDBC text value exceeds the " + limit + " byte cursor row budget"); return value;
        } finally { input.close(); }
    }
    private static void writeCursorValue(DataOutputStream out, ResultSet rows, int column, int type, int limit) throws Exception {
        if (type == Types.BINARY || type == Types.VARBINARY || type == Types.LONGVARBINARY || type == Types.BLOB) {
            byte[] value = readBoundedBytes(rows.getBinaryStream(column), limit);
            if (value == null) { out.writeByte(NULL); return; }
            out.writeByte(BYTES);
            out.writeInt(value.length);
            out.write(value);
            return;
        }
        if (type == Types.CHAR || type == Types.NCHAR || type == Types.VARCHAR || type == Types.NVARCHAR
                || type == Types.LONGVARCHAR || type == Types.LONGNVARCHAR || type == Types.CLOB || type == Types.NCLOB) {
            String value = readBoundedText(rows.getCharacterStream(column), limit);
            if (value == null) { out.writeByte(NULL); return; }
            out.writeByte(STRING);
            writeValidationText(out, value);
            return;
        }
        Object probe = rows.getObject(column);
        if (probe == null) { out.writeByte(NULL); return; }
        switch(type) {
            case Types.BOOLEAN: case Types.BIT: out.writeByte(BOOL); out.writeBoolean(rows.getBoolean(column)); return;
            case Types.TINYINT: case Types.SMALLINT: case Types.INTEGER: case Types.BIGINT: out.writeByte(INT64); out.writeLong(rows.getLong(column)); return;
            case Types.NUMERIC: case Types.DECIMAL: out.writeByte(DECIMAL); writeString(out,rows.getBigDecimal(column).toPlainString()); return;
            case Types.REAL: out.writeByte(FLOAT64); out.writeDouble((double)rows.getFloat(column)); return;
            case Types.FLOAT: case Types.DOUBLE: out.writeByte(FLOAT64); out.writeDouble(rows.getDouble(column)); return;
            case Types.DATE: case Types.TIME: case Types.TIMESTAMP: case 2013: case 2014:
                out.writeByte(STRING); writeValidationText(out,rows.getString(column)); return;
            default: throw new SQLException("JDBC type " + type + " has no lossless validation serializer");
        }
    }

    private static void writeNativeTextCursorValue(DataOutputStream out, ResultSet rows, int column, int type, int limit) throws Exception {
        String value = type == Types.CLOB || type == Types.NCLOB
                ? readBoundedText(rows.getCharacterStream(column), limit)
                : rows.getString(column);
        if (value == null) {
            if (!rows.wasNull()) throw new SQLException("Oscar JDBC returned no text for a non-null value");
            out.writeByte(NULL);
            return;
        }
        if (value.length() > limit) throw new SQLException("Oscar JDBC text value exceeds the " + limit + " byte cursor row budget");
        byte[] bytes = validationUTF8(value);
        if (bytes.length > limit) throw new SQLException("Oscar JDBC text value exceeds the " + limit + " byte cursor row budget");
        out.writeByte(STRING);
        out.writeInt(bytes.length);
        out.write(bytes);
    }
    private void fetchCursor(final long requestId, long id, int maxRows, int maxBytes) throws Exception {
        fetchCursorWithRowLimit(requestId, id, maxRows, maxBytes, maxBytes);
    }

    private void fetchMigrationCursor(long requestId, long id, int maxRows, int maxBytes) throws Exception {
        int heapBudget = (int)Math.min(MAX_FRAME - 1024, Runtime.getRuntime().maxMemory() / 8);
        int batchBudget = Math.min(maxBytes, heapBudget);
        fetchCursorWithRowLimit(requestId, id, maxRows, batchBudget, heapBudget);
    }

    private void fetchCursorWithRowLimit(long requestId, long id, int maxRows, int maxBytes, int rowBudget) throws Exception {
        if (maxRows <= 0 || maxRows > 10000 || maxBytes <= 0 || maxBytes > rowBudget || rowBudget > MAX_FRAME-1024) throw new IOException("invalid cursor fetch limit");
        Cursor c = cursors.get(id);
        if (c == null) throw new SQLException("validation cursor is closed");
        synchronized(c) {
            activeStatements.put(requestId,c.statement); activeCursors.put(requestId,c);
            try {
                final List<byte[]> result = new ArrayList<byte[]>(); int size=5;
                while (result.size() < maxRows) {
                    byte[] row = c.pending;
                    c.pending = null;
                    if (row == null) {
                        if (!c.rows.next()) { c.done=true; break; }
                        ByteArrayOutputStream bytes=new ByteArrayOutputStream(); DataOutputStream out=new DataOutputStream(bytes);
                        int count=c.metadata.getColumnCount(); out.writeInt(count);
                        for (int i = 1; i <= count; i++) {
                            int type = c.metadata.getColumnType(i);
                            if (c.nativeTextColumns != null && c.nativeTextColumns[i - 1]) {
                                writeNativeTextCursorValue(out, c.rows, i, type, rowBudget);
                            } else {
                                writeCursorValue(out, c.rows, i, type, rowBudget);
                            }
                            if (bytes.size() + 5 > rowBudget) throw new SQLException("Oscar JDBC row exceeds the " + rowBudget + " byte cursor row budget");
                        }
                        row=bytes.toByteArray();
                    }
                    if (size + row.length > maxBytes && !result.isEmpty()) { c.pending = row; break; }
                    result.add(row);
                    size += row.length;
                    if (size >= maxBytes) break;
                }
                final boolean done=c.done;
                if(done) closeCursor(id);
                writeCursorResponse(requestId, done, result, size);
            } catch(Throwable error) { closeCursor(id); throw error; }
            finally { activeStatements.remove(requestId); activeCursors.remove(requestId); }
        }
    }

    private void writeCursorResponse(long requestId, boolean done, List<byte[]> rows, int size) throws IOException {
        synchronized (outputLock) {
            output.writeInt(11 + size);
            output.writeByte(VERSION);
            output.writeByte(RESPONSE);
            output.writeLong(requestId);
            output.writeByte(0);
            output.writeBoolean(done);
            output.writeInt(rows.size());
            for (byte[] row : rows) output.write(row);
            output.flush();
        }
    }
    private void closeCursor(long id) {
        Cursor c=cursors.remove(id); if(c==null)return;
        synchronized(c) { try {c.statement.cancel();}catch(Throwable ignored){} closeQuietly(c.rows);closeQuietly(c.statement);c.session.pool.release(c.holder); }
    }

    private void beginBatch(final long requestId, long sessionId, String sql) throws Exception {
        Session s = session(sessionId);
        PooledConnection holder = s.pool.acquire();
        PreparedStatement statement = null;
        Batch opened = null;
        try {
            holder.connection.setAutoCommit(false);
            statement = holder.connection.prepareStatement(sql);
            long id = nextBatch.getAndIncrement();
            Batch batch = new Batch(id, s, holder, statement, requestId);
            opened = batch;
            batches.put(id, batch);
            if (!running || s.closed || sessions.get(sessionId) != s || requestCancelled(requestId)) {
                batch.closing = true;
                throw new SQLException("Oscar JDBC batch opening cancelled", "57014");
            }
            final long batchId = id;
            writeSuccess(requestId, new BodyWriter() {
                @Override public void write(DataOutputStream out) throws IOException { out.writeLong(batchId); }
            });
        } catch (Throwable error) {
            if (opened != null) discardBatch(opened);
            else {
                rollbackQuietly(holder.connection);
                closeQuietly(statement);
                s.pool.discard(holder);
            }
            throw error;
        }
    }

    private Batch batch(long id) throws SQLException {
        Batch result = batches.get(id);
        if (result == null) throw new SQLException("Oscar JDBC batch is closed", "25000");
        return result;
    }

    private boolean requestCancelled(long requestId) {
        Future<?> request = requests.get(requestId);
        return Thread.currentThread().isInterrupted() || (request != null && request.isCancelled());
    }

    private Batch requestBatch(long requestId, long batchId) throws SQLException {
        Batch batch = batch(batchId);
        activeBatches.put(requestId, batch);
        if (requestCancelled(requestId)) batch.closing = true;
        return batch;
    }

    private void ensureBatchOpen(Batch batch, long requestId) throws SQLException {
        if (batch.closing || batch.session.closed || requestCancelled(requestId)) {
            batch.closing = true;
            throw new SQLException("Oscar JDBC batch cancelled or closed", "57014");
        }
        if (batch.failed) throw new SQLException("Oscar JDBC batch has failed; abort it before retrying", "25000");
    }

    private static Path spoolDirectory() throws IOException {
        String configured = System.getProperty("dbgold.oscar.spoolDir", "");
        if (configured.isEmpty()) throw new IOException("Oscar bridge LOB spool directory is not configured");
        Path directory = Paths.get(configured);
        if (!Files.isDirectory(directory)) throw new IOException("Oscar bridge LOB spool directory is unavailable");
        return directory;
    }

    private void beginLOB(long requestId, long batchId, DataInputStream body) throws Exception {
        Batch batch = requestBatch(requestId, batchId);
        try {
            synchronized (batch) {
                try {
                    ensureBatchOpen(batch, requestId);
                    long id = body.readLong();
                    int kind = body.readUnsignedByte();
                    long total = body.readLong();
                    if (id <= 0 || !batch.usedLOBIds.add(id)) throw new IOException("invalid or duplicate Oscar LOB id");
                    if (kind != LOB_TEXT && kind != LOB_BINARY) throw new IOException("unsupported Oscar LOB kind " + kind);
                    if (total < 0) throw new IOException("invalid Oscar LOB length " + total);
                    Path path = Files.createTempFile(spoolDirectory(), "lob-", ".tmp");
                    try {
                        batch.lobs.put(id, new LOB(id, kind, total, path));
                    } catch (Throwable error) {
                        Files.deleteIfExists(path);
                        throw error;
                    }
                    ensureBatchOpen(batch, requestId);
                } catch (Throwable error) { batch.failed = true; throw error; }
            }
            writeSuccess(requestId, null);
        } finally { activeBatches.remove(requestId); }
    }

    private void appendLOB(long requestId, long batchId, DataInputStream body) throws Exception {
        Batch batch = requestBatch(requestId, batchId);
        try {
            synchronized (batch) {
                try {
                    ensureBatchOpen(batch, requestId);
                    LOB lob = batch.lobs.get(body.readLong());
                    long offset = body.readLong();
                    int length = body.readInt();
                    if (lob == null || lob.sealed || lob.consumed) throw new IOException("Oscar LOB is not open for upload");
                    if (length < 0 || length > MAX_LOB_CHUNK) throw new IOException("Oscar LOB chunk exceeds 1 MiB");
                    if (offset != lob.received || length > lob.total - lob.received) throw new IOException("Oscar LOB offset or length mismatch");
                    byte[] chunk = new byte[length];
                    body.readFully(chunk);
                    lob.upload.write(chunk);
                    lob.received += length;
                    ensureBatchOpen(batch, requestId);
                } catch (Throwable error) { batch.failed = true; throw error; }
            }
            writeSuccess(requestId, null);
        } finally { activeBatches.remove(requestId); }
    }

    private void finishLOB(long requestId, long batchId, long lobId) throws Exception {
        Batch batch = requestBatch(requestId, batchId);
        try {
            synchronized (batch) {
                try {
                    ensureBatchOpen(batch, requestId);
                    LOB lob = batch.lobs.get(lobId);
                    if (lob == null || lob.sealed || lob.consumed || lob.received != lob.total) throw new IOException("Oscar LOB upload is incomplete or closed");
                    lob.upload.close();
                    lob.upload = null;
                    if (lob.kind == LOB_TEXT) {
                        // JDBC's length is UTF-16 characters, not UTF-8 bytes. Decode
                        // incrementally so a large value never becomes one Java String.
                        try (Reader reader = lob.openReader()) {
                            char[] buffer = new char[8192];
                            int count;
                            while ((count = reader.read(buffer)) >= 0) {
                                lob.characters += count;
                                ensureBatchOpen(batch, requestId);
                            }
                        }
                    }
                    lob.sealed = true;
                    ensureBatchOpen(batch, requestId);
                } catch (Throwable error) { batch.failed = true; throw error; }
            }
            writeSuccess(requestId, null);
        } finally { activeBatches.remove(requestId); }
    }

    private void addBatch(long requestId, long batchId, DataInputStream body) throws Exception {
        Batch batch = requestBatch(requestId, batchId);
        try {
            synchronized (batch) {
                activeStatements.put(requestId, batch.statement);
                try {
                    ensureBatchOpen(batch, requestId);
                    int rowCount = body.readInt();
                    if (rowCount < 0 || rowCount > 1000) throw new IOException("invalid Oscar batch row count " + rowCount);
                    for (int rowIndex = 0; rowIndex < rowCount; rowIndex++) {
                        ensureBatchOpen(batch, requestId);
                        int columns = body.readInt();
                        if (columns < 0) throw new IOException("invalid Oscar batch column count");
                        if (batch.parameterTypes == null) batch.loadParameterTypes(columns);
                        for (int column = 1; column <= columns; column++) {
                            bind(batch, body, column);
                        }
                        batch.statement.addBatch();
                    }
                    batch.statement.executeBatch();
                    ensureBatchOpen(batch, requestId);
                    batch.statement.clearBatch();
                } catch (Throwable error) { batch.failed = true; throw error; }
                finally {
                    activeStatements.remove(requestId);
                    batch.releaseConsumedLOBs();
                }
            }
            writeSuccess(requestId, null);
        } finally { activeBatches.remove(requestId); }
    }

    private void bind(Batch batch, DataInputStream body, int index) throws Exception {
        bindParameter(batch.statement, batch, body, index);
    }

    private void bindParameter(PreparedStatement statement, Batch batch, DataInputStream body, int index) throws Exception {
        int kind = body.readUnsignedByte();
        switch (kind) {
            case NULL:
                int sqlType = batch != null && batch.parameterTypes != null && index <= batch.parameterTypes.length
                        ? batch.parameterTypes[index - 1] : java.sql.Types.NULL;
                if (sqlType == java.sql.Types.NULL || sqlType == 0) statement.setObject(index, null);
                else statement.setNull(index, sqlType);
                return;
            case BOOL:
                statement.setBoolean(index, body.readUnsignedByte() != 0);
                return;
            case INT64:
                statement.setLong(index, body.readLong());
                return;
            case UINT64:
            case DECIMAL:
                statement.setBigDecimal(index, new BigDecimal(readString(body)));
                return;
            case FLOAT64:
                statement.setDouble(index, body.readDouble());
                return;
            case STRING: {
                String value = readString(body);
                if (value.length() > 65535) statement.setCharacterStream(index, new StringReader(value), value.length());
                else statement.setString(index, value);
                return;
            }
            case BYTES: {
                byte[] value = readBytes(body);
                if (value.length > 65535) statement.setBinaryStream(index, new ByteArrayInputStream(value), value.length);
                else statement.setBytes(index, value);
                return;
            }
            case DATE:
                statement.setDate(index, java.sql.Date.valueOf(readString(body)));
                return;
            case TIME:
                // Oscar accepts fractional seconds more reliably as text than java.sql.Time.
                statement.setString(index, readString(body));
                return;
            case TIMESTAMP:
                statement.setTimestamp(index, Timestamp.valueOf(readString(body)));
                return;
            case LOB_REF: {
                if (batch == null) throw new IOException("unexpected query LOB reference");
                LOB lob = batch.lobs.get(body.readLong());
                if (lob == null || !lob.sealed || lob.consumed) throw new IOException("Oscar LOB reference is missing, unsealed or already consumed");
                lob.consumed = true;
                if (lob.kind == LOB_TEXT) {
                    Reader reader = lob.openReader();
                    batch.lobStreams.add(reader);
                    statement.setCharacterStream(index, reader, lob.characters);
                } else {
                    InputStream stream = Files.newInputStream(lob.path);
                    batch.lobStreams.add(stream);
                    statement.setBinaryStream(index, stream, lob.total);
                }
                return;
            }
            default:
                throw new IOException("unsupported value kind " + kind);
        }
    }

    private void commitBatch(long requestId, long batchId) throws Exception {
        Batch batch = requestBatch(requestId, batchId);
        try {
            synchronized (batch) {
                try {
                    ensureBatchOpen(batch, requestId);
                    if (!batch.lobs.isEmpty()) throw new SQLException("Oscar batch contains unconsumed or incomplete LOBs", "25000");
                    batch.closing = true;
                    batches.remove(batchId);
                    batch.holder.connection.commit();
                    batch.holder.connection.setAutoCommit(true);
                    closeQuietly(batch.statement);
                    batch.session.pool.release(batch.holder);
                    batch.disposed = true;
                } catch (Throwable error) {
                    batch.closing = true;
                    batches.remove(batchId, batch);
                    rollbackQuietly(batch.holder.connection);
                    closeQuietly(batch.statement);
                    batch.session.pool.discard(batch.holder);
                    batch.disposed = true;
                    throw error;
                } finally { batch.releaseAllLOBs(); }
            }
            writeSuccess(requestId, null);
        } finally { activeBatches.remove(requestId); }
    }

    private void discardBatch(Batch batch) {
        batch.closing = true;
        batches.remove(batch.id, batch);
        // A JDBC execution can hold the batch monitor while ignoring thread
        // interruption. Signal its statement before waiting for that monitor.
        if (!batch.disposed) try { batch.statement.cancel(); } catch (Throwable ignored) { }
        synchronized (batch) {
            if (batch.disposed) return;
            batch.disposed = true;
            rollbackQuietly(batch.holder.connection);
            closeQuietly(batch.statement);
            batch.releaseAllLOBs();
            batch.session.pool.discard(batch.holder);
        }
    }

    private void abortBatch(long requestId, long batchId) throws Exception {
        Batch batch = batches.remove(batchId);
        if (batch != null) discardBatch(batch);
        writeSuccess(requestId, null);
    }

    private static final class Worksheet {
        final Connection connection;
        final long openingRequest;
        volatile Statement statement;
        volatile boolean closed, operationActive;
        ResultSet rows;
        ResultSetMetaData metadata;
        byte[] pending;

        Worksheet(Connection connection, long request) { this.connection = connection; this.openingRequest = request; }

        void finish() {
            closeQuietly(rows);
            rows = null;
            metadata = null;
            pending = null;
            closeQuietly(statement);
            statement = null;
        }
    }

    private void openWorksheet(final long requestId, DataInputStream body) throws Exception {
        long id = body.readLong();
        String url = readString(body), user = readString(body), password = readString(body), schema = readString(body);
        ConnectionPool factory = new ConnectionPool(url, user, password, schema, 1, 0, 0, body.readInt(), body.readInt());
        Worksheet w = new Worksheet(factory.create().connection, requestId);
        boolean published = false;
        try {
            if (worksheets.putIfAbsent(id, w) != null) throw new SQLException("worksheet ID collision");
            published = true;
            if (!running || requestCancelled(requestId) || w.closed) throw new SQLException("worksheet open cancelled", "57014");
            writeSuccess(requestId, null);
        } catch (Throwable error) {
            if (published) worksheets.remove(id, w);
            closeQuietly(w.connection);
            throw error;
        }
    }

    private void closeWorksheet(long id) {
        Worksheet w = worksheets.remove(id);
        if (w == null) return;
        w.closed = true;
        if (w.operationActive) {
            // An executing commit has no Statement to cancel. Terminate this
            // worksheet's own connection without waiting for its operation lock.
            try {
                w.connection.abort(new java.util.concurrent.Executor() {
                    public void execute(Runnable cleanup) { cleanup.run(); }
                });
            } catch (Throwable unsupported) {
                closeQuietly(w.connection);
            }
        }
        synchronized (w) {
            w.finish();
            try { if (!w.connection.getAutoCommit()) rollbackQuietly(w.connection); } catch (SQLException ignored) { }
            closeQuietly(w.connection);
        }
    }

    private void worksheetOperation(long requestId, int op, DataInputStream body) throws Exception {
        Worksheet w = worksheets.get(body.readLong());
        if (w == null) throw new SQLException("Oscar worksheet is closed", "08003");
        synchronized (w) {
            w.operationActive = true;
            try {
                if (w.closed) throw new SQLException("Oscar worksheet is closed", "08003");
                if (requestCancelled(requestId)) throw new SQLException("worksheet request cancelled", "57014");
                if (op == WORKSHEET_EXECUTE) {
                    if (w.statement != null) throw new SQLException("worksheet result still open");
                    String sql = readString(body);
                    int n = body.readInt();
                    if (n < 0 || n > 65536) throw new IOException("invalid parameter count");
                    if (n == 0) {
                        w.statement = w.connection.createStatement(ResultSet.TYPE_FORWARD_ONLY, ResultSet.CONCUR_READ_ONLY);
                    } else {
                        PreparedStatement ps = w.connection.prepareStatement(sql, ResultSet.TYPE_FORWARD_ONLY, ResultSet.CONCUR_READ_ONLY);
                        w.statement = ps;
                        for (int i = 1; i <= n; i++) bindParameter(ps, null, body, i);
                    }
                    activeStatements.put(requestId, w.statement);
                    w.statement.setFetchSize(128);
                    if (requestCancelled(requestId) || w.closed) throw new SQLException("worksheet execution cancelled", "57014");
                    boolean rows = n == 0 ? w.statement.execute(sql) : ((PreparedStatement)w.statement).execute();
                    writeWorksheetHead(requestId, w, rows);
                } else if (op == WORKSHEET_TX) {
                    if (w.statement != null) throw new SQLException("worksheet result still open");
                    int action = body.readUnsignedByte();
                    if (action == 1) {
                        if (!w.connection.getAutoCommit()) throw new SQLException("worksheet transaction already active");
                        w.connection.setAutoCommit(false);
                    } else if (action == 2 || action == 3) {
                        if (w.connection.getAutoCommit()) throw new SQLException("no active worksheet transaction");
                        if (action == 2) w.connection.commit(); else w.connection.rollback();
                        w.connection.setAutoCommit(true);
                    } else throw new IOException("invalid worksheet transaction action");
                    writeSuccess(requestId, null);
                } else if (op == WORKSHEET_FINISH) {
                    w.finish();
                    writeSuccess(requestId, null);
                } else {
                    if (w.statement == null) throw new SQLException("worksheet statement is closed");
                    activeStatements.put(requestId, w.statement);
                    if (op == WORKSHEET_FETCH) fetchWorksheet(requestId, w);
                    else {
                        boolean hasRows = w.statement.getMoreResults();
                        w.rows = null;
                        w.metadata = null;
                        w.pending = null;
                        writeWorksheetHead(requestId, w, hasRows);
                    }
                }
            } catch (Throwable error) {
                w.finish();
                throw error;
            } finally {
                activeStatements.remove(requestId);
                w.operationActive = false;
            }
        }
    }

    private void writeWorksheetHead(long requestId, final Worksheet w, boolean hasRows) throws Exception {
        if (hasRows) {
            w.rows = w.statement.getResultSet();
            w.metadata = w.rows.getMetaData();
            final ByteArrayOutputStream bytes = new ByteArrayOutputStream();
            DataOutputStream meta = new DataOutputStream(bytes);
            meta.writeByte(1);
            int n = w.metadata.getColumnCount();
            if (n < 1 || n > 65536) throw new IOException("invalid worksheet column count");
            meta.writeInt(n);
            for (int i = 1; i <= n; i++) {
                writeString(meta, w.metadata.getColumnLabel(i));
                String type = w.metadata.getColumnTypeName(i);
                writeString(meta, type == null ? "" : type);
                if (bytes.size() > MAX_FRAME - 1024) throw new IOException("worksheet column metadata exceeds bridge frame");
            }
            writeSuccess(requestId, new BodyWriter() { public void write(DataOutputStream out) throws IOException { bytes.writeTo(out); } });
        } else {
            long affected;
            try { affected = w.statement.getLargeUpdateCount(); }
            catch (SQLFeatureNotSupportedException | UnsupportedOperationException | AbstractMethodError unavailable) { affected = w.statement.getUpdateCount(); }
            final long count = affected;
            if (count == -1) w.finish();
            writeSuccess(requestId, new BodyWriter() { public void write(DataOutputStream out) throws IOException {
                out.writeByte(count == -1 ? 0 : 2);
                if (count != -1) out.writeLong(count);
            } });
        }
    }

    private void fetchWorksheet(long requestId, Worksheet w) throws Exception {
        if (w.rows == null) throw new SQLException("worksheet has no current rows");
        final int rowBudget = (int)Math.min(MAX_FRAME - 1024, Runtime.getRuntime().maxMemory() / 8);
        final int batchBudget = Math.min(1 << 20, rowBudget);
        int size = 5;
        List<byte[]> rows = new ArrayList<byte[]>();
        boolean done = false;
        while (rows.size() < 128 && size < batchBudget) {
            if (requestCancelled(requestId) || w.closed) throw new SQLException("worksheet fetch cancelled", "57014");
            byte[] row = w.pending;
            w.pending = null;
            if (row == null) {
                if (!w.rows.next()) { done = true; break; }
                ByteArrayOutputStream bytes = new ByteArrayOutputStream();
                DataOutputStream out = new DataOutputStream(bytes);
                int n = w.metadata.getColumnCount();
                out.writeInt(n);
                for (int i = 1; i <= n; i++) {
                    int type = w.metadata.getColumnType(i);
                    switch (type) {
                        case Types.OTHER: case Types.ARRAY: case Types.STRUCT: case Types.SQLXML:
                        case Types.ROWID: case Types.JAVA_OBJECT: case Types.DISTINCT: case Types.REF:
                            writeNativeTextCursorValue(out, w.rows, i, type, rowBudget - bytes.size());
                            break;
                        default:
                            writeCursorValue(out, w.rows, i, type, rowBudget - bytes.size());
                    }
                    if (bytes.size() + 5 > rowBudget) throw new SQLException("worksheet row exceeds JDBC frame budget");
                }
                row = bytes.toByteArray();
            }
            if (size + row.length > batchBudget && !rows.isEmpty()) { w.pending = row; break; }
            rows.add(row);
            size += row.length;
        }
        writeCursorResponse(requestId, done, rows, size);
    }

    private void closeSession(long requestId, long sessionId) throws Exception {
        Session session = sessions.remove(sessionId);
        if (session != null) {
            session.closed = true;
            for (Cursor c : new ArrayList<Cursor>(cursors.values())) if(c.session==session) closeCursor(c.id);
            for (Map.Entry<Long, Batch> entry : new ArrayList<Map.Entry<Long, Batch>>(batches.entrySet())) {
                if (entry.getValue().session == session) {
                    Batch batch = batches.get(entry.getKey());
                    if (batch != null) discardBatch(batch);
                }
            }
            session.pool.close();
        }
        writeSuccess(requestId, null);
    }

    private void cancelRequest(long target) {
        // Interrupt before attempting any JDBC cleanup. A driver may ignore
        // Statement.cancel while its fetch holds the cursor monitor.
        Future<?> future = requests.get(target);
        if (future != null) future.cancel(true);
        final List<Batch> toAbort = new ArrayList<Batch>();
        Batch activeBatch = activeBatches.get(target);
        for (Batch batch : new ArrayList<Batch>(batches.values())) {
            if (batch == activeBatch || batch.openingRequest == target) {
                // Set this before scheduling cleanup: queued uploads must never
                // recreate files after an abort has acquired the batch monitor.
                batch.closing = true;
                toAbort.add(batch);
            }
        }
        if (running) for (Map.Entry<Long, Worksheet> entry : worksheets.entrySet()) {
            if (entry.getValue().openingRequest == target) {
                final long id = entry.getKey();
                workers.execute(new Runnable() { public void run() { closeWorksheet(id); } });
            }
        }
        final Statement statement = activeStatements.get(target);
        Cursor active = activeCursors.get(target);
        final List<Cursor> toClose = new ArrayList<Cursor>();
        for (Cursor c : new ArrayList<Cursor>(cursors.values())) {
            if (c.openingRequest == target || c == active) toClose.add(c);
        }
        // Never wait on driver calls or cursor monitors on the protocol input
        // thread: other sessions and close requests must remain serviceable.
        if (statement != null || !toClose.isEmpty() || !toAbort.isEmpty()) workers.execute(new Runnable() {
            @Override public void run() {
                if (statement != null) try { statement.cancel(); } catch (Throwable ignored) { }
                for (Batch batch : toAbort) discardBatch(batch);
                for (Cursor c : toClose) {
                    try { c.statement.cancel(); } catch (Throwable ignored) { }
                    closeCursor(c.id);
                }
            }
        });
    }

    private void closeEverything() {
        running = false;
        for (long id : worksheets.keySet()) closeWorksheet(id);
        for (Session session : sessions.values()) session.closed = true;
        for(Cursor c:new ArrayList<Cursor>(cursors.values())) closeCursor(c.id);
        for (Future<?> request : requests.values()) request.cancel(true);
        for (Statement statement : activeStatements.values()) closeQuietly(statement);
        for (Batch batch : batches.values()) discardBatch(batch);
        batches.clear();
        for (Session session : sessions.values()) session.pool.close();
        sessions.clear();
        workers.shutdownNow();
        String spool = System.getProperty("dbgold.oscar.spoolDir", "");
        if (!spool.isEmpty()) try { Files.deleteIfExists(Paths.get(spool)); } catch (IOException ignored) { }
    }

    private interface BodyWriter { void write(DataOutputStream out) throws IOException; }

    private void writeSuccess(long requestId, BodyWriter writer) {
        try {
            ByteArrayOutputStream bytes = new ByteArrayOutputStream();
            DataOutputStream body = new DataOutputStream(bytes);
            body.writeByte(VERSION);
            body.writeByte(RESPONSE);
            body.writeLong(requestId);
            body.writeByte(0);
            if (writer != null) writer.write(body);
            writeFrame(bytes.toByteArray());
        } catch (IOException error) {
            System.err.println("Oscar bridge response failed: " + safeMessage(error));
        }
    }

    private void writeThrowable(long requestId, Throwable error) {
        SQLException sql = findSQLException(error);
        String state = sql == null || sql.getSQLState() == null ? "" : sql.getSQLState();
        int code = sql == null ? 0 : sql.getErrorCode();
        String message = safeMessage(error);
        if (error instanceof BatchUpdateException) {
            message += " (successful batch entries: " + ((BatchUpdateException) error).getUpdateCounts().length + ")";
        }
        writeError(requestId, state, code, message, findDatabaseDiagnostic(sql));
    }

    private void writeError(long requestId, String state, int code, String message) {
        writeError(requestId, state, code, message, null);
    }

    private void writeError(long requestId, String state, int code, String message, SQLException diagnostic) {
        try {
            ByteArrayOutputStream bytes = new ByteArrayOutputStream();
            DataOutputStream body = new DataOutputStream(bytes);
            body.writeByte(VERSION);
            body.writeByte(RESPONSE);
            body.writeLong(requestId);
            body.writeByte(1);
            writeString(body, state);
            body.writeInt(code);
            writeString(body, message);
            // Keep the contextual diagnostic readable by older Go clients.
            // Newer clients can also read the database exception unmodified.
            if (diagnostic != null) {
                writeString(body, diagnostic.getSQLState() == null ? "" : diagnostic.getSQLState());
                body.writeInt(diagnostic.getErrorCode());
                writeString(body, safeMessage(diagnostic));
            }
            writeFrame(bytes.toByteArray());
        } catch (IOException error) {
            System.err.println("Oscar bridge error response failed: " + safeMessage(error));
        }
    }

    private void writeFrame(byte[] frame) throws IOException {
        synchronized (outputLock) {
            output.writeInt(frame.length);
            output.write(frame);
            output.flush();
        }
    }

    private static SQLException findSQLException(Throwable error) {
        Throwable current = error;
        while (current != null) {
            if (current instanceof SQLException) return (SQLException) current;
            current = current.getCause();
        }
        return null;
    }

    private static SQLException findDatabaseDiagnostic(SQLException error) {
        Set<SQLException> seen = Collections.newSetFromMap(new IdentityHashMap<SQLException, Boolean>());
        // A batch exception can provide only counts and generic text. Its
        // next exception commonly carries the actual failed statement.
        SQLException current = error instanceof BatchUpdateException ? error.getNextException() : error;
        while (current != null && seen.add(current)) {
            if (hasDatabaseDiagnostic(current)) return current;
            current = current.getNextException();
        }
        return error != null && hasDatabaseDiagnostic(error) ? error : null;
    }

    private static boolean hasDatabaseDiagnostic(SQLException error) {
        if (error.getErrorCode() != 0) return true;
        String state = error.getSQLState();
        // The bridge emits these states itself when sessions or batches close.
        return state != null && !state.isEmpty() && !state.startsWith("08") && !"25000".equals(state) && !"57014".equals(state);
    }

    private static String safeMessage(Throwable error) {
        String message = error.getMessage();
        return message == null || message.trim().isEmpty() ? error.getClass().getSimpleName() : message;
    }

	private static String driverVersion() {
		try {
			Class<?> driver = Class.forName("com.oscar.Driver");
			Object value = driver.getMethod("getVersion").invoke(null);
			return value == null ? "unknown" : value.toString();
		} catch (Throwable ignored) {
			return "unknown";
		}
	}

    private static String readString(DataInputStream in) throws IOException {
        int length = in.readInt();
        if (length < 0 || length > MAX_FRAME) throw new IOException("invalid string length " + length);
        byte[] value = new byte[length];
        in.readFully(value);
        return new String(value, StandardCharsets.UTF_8);
    }

    private static byte[] readBytes(DataInputStream in) throws IOException {
        int length = in.readInt();
        if (length < 0 || length > MAX_FRAME) throw new IOException("invalid byte array length " + length);
        byte[] value = new byte[length];
        in.readFully(value);
        return value;
    }

    private static void writeString(DataOutputStream out, String value) throws IOException {
        byte[] bytes = value.getBytes(StandardCharsets.UTF_8);
        out.writeInt(bytes.length);
        out.write(bytes);
    }

    private static void closeQuietly(AutoCloseable value) {
        if (value != null) try { value.close(); } catch (Throwable ignored) { }
    }

    private static void rollbackQuietly(Connection connection) {
        if (connection != null) try { connection.rollback(); } catch (Throwable ignored) { }
    }

    private static final class Session {
        final ConnectionPool pool;
        volatile boolean closed;
        Session(String url, String username, String password, String schema, int maxOpen,
                int maxIdle, long lifetimeMs, int loginTimeoutMs, int socketTimeoutMs) {
            this.pool = new ConnectionPool(url, username, password, schema, maxOpen, maxIdle,
                    lifetimeMs, loginTimeoutMs, socketTimeoutMs);
        }
    }

    private static final class ColumnDescription {
        final String name,type; final int sqlType,ordinal; final long size,scale;
        ColumnDescription(String name,String type,int sqlType,long size,long scale,int ordinal){this.name=name;this.type=type;this.sqlType=sqlType;this.size=size;this.scale=scale;this.ordinal=ordinal;}
    }
    private static final class PrimaryColumn { final String name; final int ordinal; PrimaryColumn(String name,int ordinal){this.name=name;this.ordinal=ordinal;} }
    private static final class Cursor {
        final long id,openingRequest; final Session session; final PooledConnection holder; final Statement statement; final ResultSet rows; final ResultSetMetaData metadata; byte[] pending; boolean done;
        final boolean[] nativeTextColumns;

        Cursor(long id, long openingRequest, Session session, PooledConnection holder,
               Statement statement, ResultSet rows, Set<Integer> textColumns) throws SQLException {
            this.id = id;
            this.openingRequest = openingRequest;
            this.session = session;
            this.holder = holder;
            this.statement = statement;
            this.rows = rows;
            this.metadata = rows.getMetaData();
            this.nativeTextColumns = textColumns == null ? null : new boolean[metadata.getColumnCount()];
            if (textColumns != null) {
                for (int column : textColumns) {
                    if (column >= nativeTextColumns.length) throw new SQLException("Oscar text cursor column outside result set");
                    nativeTextColumns[column] = true;
                }
            }
        }
    }

    private static final class Batch {
        final long id;
        final Session session;
        final PooledConnection holder;
        final PreparedStatement statement;
        final long openingRequest;
        final Map<Long, LOB> lobs = new ConcurrentHashMap<Long, LOB>();
        final Set<Long> usedLOBIds = new HashSet<Long>();
        final List<AutoCloseable> lobStreams = new ArrayList<AutoCloseable>();
        volatile boolean closing;
        boolean failed;
        volatile boolean disposed;
        int[] parameterTypes;

        Batch(long id, Session session, PooledConnection holder, PreparedStatement statement, long openingRequest) {
            this.id = id;
            this.session = session;
            this.holder = holder;
            this.statement = statement;
            this.openingRequest = openingRequest;
        }

        void releaseConsumedLOBs() {
            for (AutoCloseable stream : lobStreams) closeQuietly(stream);
            lobStreams.clear();
            for (LOB lob : new ArrayList<LOB>(lobs.values())) {
                if (lob.consumed) { lob.close(); lobs.remove(lob.id); }
            }
        }

        void releaseAllLOBs() {
            for (AutoCloseable stream : lobStreams) closeQuietly(stream);
            lobStreams.clear();
            for (LOB lob : lobs.values()) lob.close();
            lobs.clear();
        }

        void loadParameterTypes(int columns) {
            parameterTypes = new int[columns];
            try {
                ParameterMetaData metadata = statement.getParameterMetaData();
                for (int i = 0; i < columns; i++) parameterTypes[i] = metadata.getParameterType(i + 1);
            } catch (Throwable ignored) {
                parameterTypes = new int[columns];
            }
        }
    }

    private static final class LOB {
        final long id, total;
        final int kind;
        final Path path;
        OutputStream upload;
        long received, characters;
        boolean sealed, consumed;

        LOB(long id, int kind, long total, Path path) throws IOException {
            this.id = id; this.kind = kind; this.total = total; this.path = path;
            this.upload = Files.newOutputStream(path);
        }

        Reader openReader() throws IOException {
            return new InputStreamReader(Files.newInputStream(path), StandardCharsets.UTF_8.newDecoder()
                    .onMalformedInput(CodingErrorAction.REPORT).onUnmappableCharacter(CodingErrorAction.REPORT));
        }

        void close() {
            closeQuietly(upload); upload = null;
            try { Files.deleteIfExists(path); } catch (IOException ignored) { }
        }
    }

    private static final class PooledConnection {
        final Connection connection;
        final long createdAt;
        PooledConnection(Connection connection) {
            this.connection = connection;
            this.createdAt = System.currentTimeMillis();
        }
    }

    private static final class ConnectionPool {
        final String url;
        final String username;
        final String password;
        final String schema;
        final int maxOpen;
        final int maxIdle;
        final long lifetimeMs;
        final int loginTimeoutMs;
        final int socketTimeoutMs;
        final ArrayDeque<PooledConnection> idle = new ArrayDeque<PooledConnection>();
        int open;
        boolean closed;

        ConnectionPool(String url, String username, String password, String schema, int maxOpen,
                int maxIdle, long lifetimeMs, int loginTimeoutMs, int socketTimeoutMs) {
            this.url = url;
            this.username = username;
            this.password = password;
            this.schema = schema;
            this.maxOpen = Math.max(1, maxOpen);
            this.maxIdle = Math.max(0, Math.min(maxIdle, this.maxOpen));
            this.lifetimeMs = Math.max(0, lifetimeMs);
            this.loginTimeoutMs = Math.max(0, loginTimeoutMs);
            this.socketTimeoutMs = Math.max(0, socketTimeoutMs);
        }

        void test() throws Exception {
            PooledConnection holder = acquire();
            try {
                if (!holder.connection.isValid(Math.max(1, loginTimeoutMs / 1000))) {
                    throw new SQLException("Oscar JDBC connection validation failed", "08006");
                }
            } finally {
                release(holder);
            }
        }

        synchronized PooledConnection acquire() throws Exception {
            while (true) {
                if (closed) throw new SQLException("Oscar JDBC connection pool is closed", "08003");
                while (!idle.isEmpty()) {
                    PooledConnection holder = idle.pop();
                    if (expired(holder) || holder.connection.isClosed()) {
                        closeQuietly(holder.connection);
                        open--;
                        continue;
                    }
                    return holder;
                }
                if (open < maxOpen) {
                    open++;
                    try {
                        return create();
                    } catch (Throwable error) {
                        open--;
                        notifyAll();
                        throw error;
                    }
                }
                wait(1000L);
            }
        }

        private PooledConnection create() throws Exception {
            Properties props = new Properties();
            props.setProperty("user", username);
            props.setProperty("password", password);
            props.setProperty("LOGINTIMEOUT", Integer.toString(loginTimeoutMs));
            props.setProperty("SOCKETTIMEOUT", Integer.toString(socketTimeoutMs));
            props.setProperty("tcpKeepAlive", "true");
            props.setProperty("loglevel", "0");
            Connection connection = DriverManager.getConnection(url, props);
            try {
                if (schema != null && !schema.isEmpty()) connection.setSchema(schema);
                return new PooledConnection(connection);
            } catch (Throwable error) {
                closeQuietly(connection);
                throw error;
            }
        }

        synchronized void release(PooledConnection holder) {
            if (holder == null) return;
            if (closed || expired(holder) || idle.size() >= maxIdle) {
                closeQuietly(holder.connection);
                open--;
            } else {
                idle.push(holder);
            }
            notifyAll();
        }

        synchronized void discard(PooledConnection holder) {
            if (holder != null) {
                closeQuietly(holder.connection);
                open--;
                notifyAll();
            }
        }

        synchronized void close() {
            closed = true;
            while (!idle.isEmpty()) {
                closeQuietly(idle.pop().connection);
                open--;
            }
            notifyAll();
        }

        private boolean expired(PooledConnection holder) {
            return lifetimeMs > 0 && System.currentTimeMillis() - holder.createdAt >= lifetimeMs;
        }
    }
}
