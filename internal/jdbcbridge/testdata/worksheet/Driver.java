package com.oscar;

import java.io.StringReader;
import java.lang.reflect.*;
import java.sql.*;
import java.util.Properties;
import java.util.logging.Logger;

// Minimal stateful JDBC endpoint for the Go-to-Java worksheet protocol test.
public final class Driver implements java.sql.Driver {
    static { try { DriverManager.registerDriver(new Driver()); } catch (SQLException e) { throw new ExceptionInInitializerError(e); } }
    public static String getVersion() { return "worksheet-test"; }
    public boolean acceptsURL(String url) { return "jdbc:worksheet:test".equals(url); }
    public int getMajorVersion() { return 1; }
    public int getMinorVersion() { return 0; }
    public boolean jdbcCompliant() { return false; }
    public Logger getParentLogger() { return Logger.getGlobal(); }
    public DriverPropertyInfo[] getPropertyInfo(String url, Properties p) { return new DriverPropertyInfo[0]; }

    private static <T> T proxy(Class<T> kind, InvocationHandler handler) {
        return kind.cast(Proxy.newProxyInstance(kind.getClassLoader(), new Class<?>[] {kind}, handler));
    }

    private static ResultSet rows(final String label, final int count) {
        ResultSetMetaData meta = proxy(ResultSetMetaData.class,(p,m,a)->{
            switch (m.getName()) {
                case "getColumnCount": return 1;
                case "getColumnLabel": return label;
                case "getColumnType": return Types.VARCHAR;
                case "getColumnTypeName": return "varchar";
                default: throw new SQLException("unexpected metadata call " + m);
            }
        });
        final int[] i = {0};
        return proxy(ResultSet.class,(p,m,a)->{
            switch(m.getName()) {
                case "next": return ++i[0] <= count;
                case "getMetaData": return meta;
                case "getCharacterStream": return new StringReader(Integer.toString(i[0]));
                case "close": return null;
                default: throw new SQLException("unexpected rows call " + m);
            }
        });
    }
    public Connection connect(String url, Properties props) {
        if (!acceptsURL(url)) return null;
        final boolean[] autoCommit = {true};
        final int[] value = {0,0};
        return proxy(Connection.class,(p,m,a)->{
            switch(m.getName()) {
                case "setAutoCommit": autoCommit[0]=(boolean)a[0]; return null;
                case "getAutoCommit": return autoCommit[0];
                case "commit": value[1]=value[0]; return null;
                case "rollback": value[0]=value[1]; return null;
                case "createStatement": case "prepareStatement":
                    final int[] position = {0};
                    final long[] parameter = {0};
                    final String[] sql = {a[0] instanceof String ? (String)a[0] : ""};
                    return proxy(PreparedStatement.class,(ps,method,args)->{
                        switch(method.getName()) {
                            case "execute":
                                if (args!=null && args.length>0) sql[0]=(String)args[0];
                                if (sql[0].equals("add ?")) value[0] += parameter[0];
                                if (sql[0].equals("sleep")) Thread.sleep(60000);
                                return sql[0].equals("multi") || sql[0].equals("value");
                            case "setLong": parameter[0]=(long)args[1];return null;
                            case "getMoreResults":
                                return sql[0].equals("multi") && ++position[0]==2;
                            case "getLargeUpdateCount":
                                if (sql[0].equals("multi") && position[0]==1) return 3000000000L;
                                return -1L;
                            case "getResultSet":
                                if (sql[0].equals("value"))return rows("value",value[0]);
                                return position[0]==0?rows("paged",261):rows("empty",0);
                            case "cancel": case "close": case "setFetchSize": return null;
                            default:throw new SQLException("unexpected statement call " + method);
                        }
                    });
                case "setSchema": case "close": return null;
                default: throw new SQLException("unexpected connection call " + m);
            }
        });
    }
}
